package controlplane

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/onprem-ai/platform/planes/control/ctl/internal/engine"
)

// The database dump an update takes before its migrations, so a release that
// does not become healthy can go back to the previous one with the database as
// that release left it: the previous release refuses a database a newer one
// migrated.
//
// The dumps live in state/database-dumps/, one file per update, named after the
// update request; the newest DatabaseDumpsKept (by when each was written) stay,
// older ones are removed after each new dump. A dump is PostgreSQL's custom format
// (pg_dump -Fc), the one the backup guide uses, so an operator restores one by
// hand the same way.

// DatabaseDumpsKept is how many dumps an install directory keeps.
const DatabaseDumpsKept = 3

const databaseDumpSuffix = ".dump"

// DatabaseDumpsDirectory holds the dumps the updates took.
func (l Layout) DatabaseDumpsDirectory() string {
	return filepath.Join(l.StateDirectory(), "database-dumps")
}

// DatabaseDumpFile is the dump the update with this request id takes before its
// migrations. Only a complete dump has this name, so a file here means the
// update went on to its migrations (Updater.carryOut runs them right after);
// RecoverInterruptedUpdate restores it.
func (l Layout) DatabaseDumpFile(updateRequestID string) string {
	return filepath.Join(l.DatabaseDumpsDirectory(), updateRequestID+databaseDumpSuffix)
}

// databaseService is the compose file's database service.
const databaseService = "postgres"

// The database's name and owner in the compose file's postgres service.
//
// The dump's session carries its own application name, so that the update job
// can end exactly that session when its time limit ends the save (an ended
// client does not end the session inside the database): no other session of
// the stack, and no backup an operator runs by hand with pg_dump's own default
// name, is named so (endDatabaseSessions).
var dumpCommand = []string{"pg_dump", "-U", "onprem_ai", "-d", "dbname=onprem_ai application_name=" + UpdateDatabaseSaveApplicationName, "-Fc"}

// UpdateDatabaseSaveApplicationName is the application name of the database
// session of the update's save.
const UpdateDatabaseSaveApplicationName = "onprem-ai-update-database-save"

// UpdateMigrationApplicationName is the application name of the database
// session of the update's migrations. The init step sets it on the connection
// that runs them: MIGRATION_APPLICATION_NAME in
// planes/control/backend/control_plane/initialize.py, which must stay the same
// text (TestTheInitStepNamesItsMigrationSession reads it there).
const UpdateMigrationApplicationName = "onprem-ai-update-migration"

// sessionsEndPollInterval is how often endDatabaseSessions asks the database
// whether the sessions it ended are gone.
const sessionsEndPollInterval = time.Second

// endDatabaseSessions ends the database sessions that carry an application name
// and waits until the database lists none: ending the client program or the
// container of a statement does not end the statement inside the database,
// which keeps running, with its locks, until it ends by itself. The sessions
// are asked of the database service the way the dump is, as its own user, and
// only in this database (datname). Every round asks to end the sessions again
// before it counts them, so a session that appeared late is ended too. It
// answers how many sessions it ended in all. An error says what could not be
// done; a session still listed when ctx ends is an error, never a success.
func (u *Updater) endDatabaseSessions(ctx context.Context, applicationName string) (ended int, err error) {
	for {
		output, err := u.Stack.Exec(ctx, databaseService, databaseSessionCommand(endSessionsStatement(applicationName)))
		if err != nil {
			return ended, fmt.Errorf("the database was not asked to end the sessions named %s: %w", applicationName, err)
		}
		endedNow, err := sessionCount(output, applicationName, "ended")
		if err != nil {
			return ended, err
		}
		ended += endedNow
		output, err = u.Stack.Exec(ctx, databaseService, databaseSessionCommand(countSessionsStatement(applicationName)))
		if err != nil {
			return ended, fmt.Errorf("the database did not say whether the sessions named %s ended: %w", applicationName, err)
		}
		open, err := sessionCount(output, applicationName, "open")
		if err != nil {
			return ended, err
		}
		if open == 0 {
			return ended, nil
		}
		timer := time.NewTimer(sessionsEndPollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ended, fmt.Errorf("%d database sessions named %s were still open when the wait for them ended: %w", open, applicationName, ctx.Err())
		case <-timer.C:
		}
	}
}

// endSessionsStatement asks the database to end the sessions of an
// application name in the current database, and answers how many it ended.
func endSessionsStatement(applicationName string) string {
	return "SELECT count(pg_terminate_backend(pid)) FROM pg_stat_activity WHERE application_name = '" + applicationName +
		"' AND datname = current_database() AND pid <> pg_backend_pid()"
}

// countSessionsStatement asks how many sessions of an application name the
// current database has.
func countSessionsStatement(applicationName string) string {
	return "SELECT count(*) FROM pg_stat_activity WHERE application_name = '" + applicationName + "' AND datname = current_database()"
}

// sessionCount reads the one number the database answered.
func sessionCount(output, applicationName, what string) (int, error) {
	count, err := strconv.Atoi(strings.TrimSpace(output))
	if err != nil {
		return 0, fmt.Errorf("the database answered %q, not a number, when asked how many sessions named %s were %s", errorreportsCrop(output, 100), applicationName, what)
	}
	return count, nil
}

// databaseSessionCommand is psql's command line for one statement that answers
// one value, in the database service.
func databaseSessionCommand(statement string) []string {
	return []string{"psql", "-X", "-q", "-t", "-A", "-U", "onprem_ai", "-d", "onprem_ai", "-c", statement}
}

// restoreScript puts a dump (on its standard input) back as the whole public
// schema, run in the postgres service by restoreCommand. pg_restore --clean
// is not enough: it drops only the objects the dump holds, so a table or type
// a newer release's migrations added would stay, and the next update that
// brings the same migration would fail on it ("already exists").
//
// It converts the dump to SQL first, so a damaged dump stops the restore
// before anything changes. Then one transaction drops the schema, creates it
// as a fresh database has it (owned by pg_database_owner, usable by everyone)
// and applies the SQL; any error rolls all of it back. The roles' grants on
// the schema are not part of a dump: the release's init step grants them
// again at its start (api_gateway_database_role.py).
const restoreScript = `set -eu
sql=$(mktemp)
trap 'rm -f "$sql"' EXIT
pg_restore --no-owner -f "$sql"
psql -X -q -v ON_ERROR_STOP=1 --single-transaction -U onprem_ai -d onprem_ai \
  -c 'DROP SCHEMA public CASCADE' \
  -c 'CREATE SCHEMA public AUTHORIZATION pg_database_owner' \
  -c 'GRANT USAGE ON SCHEMA public TO PUBLIC' \
  -f "$sql"`

// restoreCommand runs restoreScript; its name ("onprem-ai-restore") is the
// script's $0, which a process list shows.
var restoreCommand = []string{"sh", "-c", restoreScript, "onprem-ai-restore"}

// dumpDatabase writes the running database to a new dump named after the
// update, keeps the newest DatabaseDumpsKept, and answers the dump's path.
func (u *Updater) dumpDatabase(ctx context.Context, name string) (string, error) {
	directory := u.Layout.DatabaseDumpsDirectory()
	if err := u.Machine.Directory(directory, 0o700); err != nil {
		return "", err
	}
	path := u.Layout.DatabaseDumpFile(name)
	partial := path + ".partial"
	file, err := os.OpenFile(u.Machine.path(partial), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return "", fmt.Errorf("could not create %s: %w", partial, err)
	}
	var stderr bytes.Buffer
	code, execErr := u.Stack.ExecAttached(ctx, databaseService, dumpCommand, nil, file, &stderr)
	closeErr := file.Close()
	if execErr == nil && code != 0 {
		execErr = fmt.Errorf("pg_dump exited with %d: %s", code, strings.TrimSpace(stderr.String()))
	}
	if execErr == nil {
		execErr = closeErr
	}
	if execErr != nil {
		_ = os.Remove(u.Machine.path(partial))
		return "", execErr
	}
	// Only a complete dump gets the name a later update looks for.
	if err := os.Rename(u.Machine.path(partial), u.Machine.path(path)); err != nil {
		return "", fmt.Errorf("could not move the dump to %s: %w", path, err)
	}
	u.removeOldDatabaseDumps()
	return path, nil
}

// removeOldDatabaseDumps keeps the newest DatabaseDumpsKept dumps. A dump that
// cannot be removed stays until the next update, and the log says so.
func (u *Updater) removeOldDatabaseDumps() {
	directory := u.Machine.path(u.Layout.DatabaseDumpsDirectory())
	entries, err := os.ReadDir(directory)
	if err != nil {
		u.log("Could not list the database dumps in %s (%v); none was removed.", u.Layout.DatabaseDumpsDirectory(), err)
		return
	}
	type dump struct {
		name     string
		modified time.Time
	}
	var dumps []dump
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), databaseDumpSuffix) {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			u.log("Could not read the database dump %s (%v); it is kept.", entry.Name(), err)
			continue
		}
		dumps = append(dumps, dump{name: entry.Name(), modified: info.ModTime()})
	}
	// Oldest first, by when each was written.
	slices.SortFunc(dumps, func(a, b dump) int { return a.modified.Compare(b.modified) })
	for len(dumps) > DatabaseDumpsKept {
		if err := os.Remove(filepath.Join(directory, dumps[0].name)); err != nil {
			u.log("Could not remove the old database dump %s (%v); it stays until the next update.", dumps[0].name, err)
		}
		dumps = dumps[1:]
	}
}

// errDatabaseDumpMissing is a dump an update recorded that is no longer on the
// disk.
var errDatabaseDumpMissing = errors.New("the save is missing")

// putBackDatabase restores an update's dump before anything of the release
// before the update starts, on the update's way back (Updater.rollBack) and in
// the recovery of an update that stopped without its outcome
// (RecoverInterruptedUpdate). The order: the caller has stopped the stack
// (nothing reads or writes the database while it is replaced) and put the
// release before the update back; here its database service is started alone
// and the dump restored into it; the caller starts the rest afterwards.
func putBackDatabase(ctx context.Context, machine Machine, stack engine.Stack, dump string) error {
	if !machine.Exists(dump) {
		return fmt.Errorf("%w: %s", errDatabaseDumpMissing, dump)
	}
	if err := stack.StartAndWaitHealthy(ctx, installed, []string{databaseService}, HealthTimeout, nil); err != nil {
		return fmt.Errorf("the database service did not start: %w", err)
	}
	return restoreDatabase(ctx, machine, stack, dump)
}

// restoreDatabase puts a dump back into the running postgres service as the
// whole public schema, in one transaction (restoreScript): the database is
// either exactly the dump's or as it was. The update's
// way back (Updater.rollBack) and the recovery of an update that stopped
// without its outcome (RecoverInterruptedUpdate) both restore through it.
func restoreDatabase(ctx context.Context, machine Machine, stack engine.Stack, path string) error {
	file, err := os.Open(machine.path(path)) //nolint:gosec // an update's dump under the state directory
	if err != nil {
		return fmt.Errorf("could not open %s: %w", path, err)
	}
	defer func() { _ = file.Close() }() // read only: a close error loses nothing
	var stdout, stderr bytes.Buffer
	code, err := stack.ExecAttached(ctx, databaseService, restoreCommand, file, &stdout, &stderr)
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("the restore exited with %d: %s", code, strings.TrimSpace(stderr.String()))
	}
	return nil
}
