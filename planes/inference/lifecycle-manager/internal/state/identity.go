// Identity resolution and hardware-inventory persistence: evidence
// precedence, the NUL-joined SHA-256 evidence hash, PCI address
// normalization, the no-write fast path for providers that identify their
// own devices, and the singleton inventory blob.

package state

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/domain"
)

// The evidence kinds, exactly as the table's CHECK constraint names them.
const (
	evidenceKindProviderDeviceID = "provider-device-id"
	evidenceKindPCIAddress       = "pci-address"
	evidenceKindFingerprint      = "fingerprint"
)

// pendingComputeDeviceIdentity is one identity to persist or reuse, computed
// before the write lock so the transaction performs database work only.
type pendingComputeDeviceIdentity struct {
	provider                 string
	evidenceKind             string
	evidenceHash             string
	candidateComputeDeviceID string
}

// ResolveComputeDeviceIdentities maps provider observations to identity-stable
// devices. A provider that reports its own stable device id (NVIDIA does)
// needs no database work at all; everything else is matched by evidence hash
// inside one immediate transaction, reusing the stored id when the evidence
// was seen before and minting one when it was not.
func (s *Store) ResolveComputeDeviceIdentities(
	ctx context.Context,
	observations []domain.ComputeDeviceObservation,
) ([]domain.ComputeDevice, error) {
	pendingIdentities := make([]*pendingComputeDeviceIdentity, len(observations))
	var identityWrites []*pendingComputeDeviceIdentity
	for index, observation := range observations {
		if observation.ComputeDeviceID != nil {
			continue
		}
		evidenceKind, evidenceHash, err := computeDeviceIdentityEvidence(observation)
		if err != nil {
			return nil, err
		}
		pending := &pendingComputeDeviceIdentity{
			provider:                 observation.Provider,
			evidenceKind:             evidenceKind,
			evidenceHash:             evidenceHash,
			candidateComputeDeviceID: uuid.NewString(),
		}
		pendingIdentities[index] = pending
		identityWrites = append(identityWrites, pending)
	}

	seenHashes := map[string]bool{}
	for _, write := range identityWrites {
		if seenHashes[write.evidenceHash] {
			return nil, fmt.Errorf( //nolint:staticcheck // deliberately capitalized operator-facing wording, pinned by tests
				"Cannot assign stable identities to indistinguishable compute devices; " +
					"the provider must report a stable device ID, PCI address, or unique " +
					"persistent device-path evidence",
			)
		}
		seenHashes[write.evidenceHash] = true
	}

	resolvedByHash := map[string]string{}
	if len(identityWrites) > 0 {
		s.mu.Lock()
		defer s.mu.Unlock()
		// BEGIN IMMEDIATE takes the write lock up front and the commit
		// releases it at the end: the exclusive-then-commit discipline over
		// the one serialized connection.
		committed := false
		if _, err := s.db.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
			return nil, fmt.Errorf("could not take the write lock to resolve compute-device identities in %s: %w", s.databasePath, err)
		}
		defer func() {
			if !committed {
				_, _ = s.db.ExecContext(context.Background(), "ROLLBACK")
			}
		}()
		for _, write := range identityWrites {
			var existingID string
			err := s.db.QueryRowContext(
				ctx,
				"SELECT compute_device_id FROM compute_device_identities WHERE evidence_hash = ?",
				write.evidenceHash,
			).Scan(&existingID)
			switch err {
			case nil:
				resolvedByHash[write.evidenceHash] = existingID
				if _, err := s.db.ExecContext(
					ctx,
					"UPDATE compute_device_identities SET last_observed_at = datetime('now') WHERE evidence_hash = ?",
					write.evidenceHash,
				); err != nil {
					return nil, fmt.Errorf("could not refresh the compute-device identity evidence in %s: %w", s.databasePath, err)
				}
			case sql.ErrNoRows:
				resolvedByHash[write.evidenceHash] = write.candidateComputeDeviceID
				if _, err := s.db.ExecContext(
					ctx,
					`INSERT INTO compute_device_identities (
						evidence_hash, compute_device_id, provider, evidence_kind,
						first_observed_at, last_observed_at
					) VALUES (?, ?, ?, ?, datetime('now'), datetime('now'))`,
					write.evidenceHash, write.candidateComputeDeviceID, write.provider, write.evidenceKind,
				); err != nil {
					return nil, fmt.Errorf("could not persist a compute-device identity in %s: %w", s.databasePath, err)
				}
			default:
				return nil, fmt.Errorf("could not read the compute-device identities from %s: %w", s.databasePath, err)
			}
		}
		if _, err := s.db.ExecContext(ctx, "COMMIT"); err != nil {
			return nil, fmt.Errorf("could not commit the compute-device identities in %s: %w", s.databasePath, err)
		}
		committed = true
	}

	devices := make([]domain.ComputeDevice, 0, len(observations))
	for index, observation := range observations {
		if observation.ComputeDeviceID != nil {
			devices = append(devices, observation.ToComputeDevice(*observation.ComputeDeviceID))
			continue
		}
		resolved, ok := resolvedByHash[pendingIdentities[index].evidenceHash]
		if !ok {
			return nil, fmt.Errorf("the compute-device identity resolver produced no id for a device from provider %q", observation.Provider)
		}
		devices = append(devices, observation.ToComputeDevice(resolved))
	}
	return devices, nil
}

// computeDeviceIdentityEvidence applies the evidence precedence: the
// provider's own device id, then the normalized PCI address, then a JSON
// fingerprint of the stable descriptive fields.
func computeDeviceIdentityEvidence(
	observation domain.ComputeDeviceObservation,
) (string, string, error) {
	var evidenceKind, evidenceValue string
	switch {
	case observation.ProviderDeviceID != nil:
		evidenceKind = evidenceKindProviderDeviceID
		evidenceValue = *observation.ProviderDeviceID
	case observation.Pci != nil && observation.Pci.Address != nil:
		evidenceKind = evidenceKindPCIAddress
		evidenceValue = normalizePCIAddress(*observation.Pci.Address)
	default:
		kind := ""
		if observation.Kind != nil {
			kind = string(*observation.Kind)
		}
		fingerprint := map[string]any{
			"kind":                     nullableString(kind),
			"vendor":                   nullableStringPtr(observation.Vendor),
			"model":                    nullableStringPtr(observation.Model),
			"display_name":             nullableStringPtr(observation.DisplayName),
			"parent_compute_device_id": nullableStringPtr(observation.ParentComputeDeviceID),
			"partition_profile":        nullableStringPtr(observation.PartitionProfile),
		}
		if observation.Vendor == nil && observation.Model == nil && observation.DisplayName == nil {
			return "", "", fmt.Errorf( //nolint:staticcheck // deliberately capitalized operator-facing wording, pinned by tests
				"Provider %q supplied no stable identity evidence for a compute device",
				observation.Provider,
			)
		}
		blob, err := marshalFingerprint(fingerprint)
		if err != nil {
			return "", "", fmt.Errorf("could not serialize the compute-device identity fingerprint: %w", err)
		}
		evidenceKind = evidenceKindFingerprint
		evidenceValue = string(blob)
	}
	evidence := fmt.Sprintf("%s\x00%s\x00%s", observation.Provider, evidenceKind, evidenceValue)
	digest := sha256.Sum256([]byte(evidence))
	return evidenceKind, hex.EncodeToString(digest[:]), nil
}

// marshalFingerprint renders the fingerprint JSON in its frozen spelling:
// sorted keys, compact separators, and no HTML escaping, pinned by tests.
func marshalFingerprint(fingerprint map[string]any) ([]byte, error) {
	var builder strings.Builder
	encoder := json.NewEncoder(&builder)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(fingerprint); err != nil {
		return nil, err
	}
	// json.Encoder appends a newline; the frozen spelling carries none.
	return []byte(strings.TrimSuffix(builder.String(), "\n")), nil
}

var pciAddressPattern = regexp.MustCompile(
	`^(?:(?P<domain>[0-9a-f]{4}|[0-9a-f]{8}):)?` +
		`(?P<bus>[0-9a-f]{2}):(?P<device>[0-9a-f]{2})\.(?P<function>[0-7])$`,
)

// normalizePCIAddress lowercases and zero-pads the PCI domain to eight hex
// digits, so 0000:3b:00.0 and 3b:00.0 are one address.
func normalizePCIAddress(address string) string {
	normalized := strings.TrimSpace(strings.ToLower(address))
	match := pciAddressPattern.FindStringSubmatch(normalized)
	if match == nil {
		return normalized
	}
	domain := 0
	if match[1] != "" {
		_, _ = fmt.Sscanf(match[1], "%x", &domain)
	}
	return fmt.Sprintf("%08x:%s:%s.%s", domain, match[2], match[3], match[4])
}

// StoreHardwareInventory persists the singleton inventory blob, whose bytes
// the caller produces; keeping the serialization out of this package keeps
// the persistence layer decoupled from the hardware model.
func (s *Store) StoreHardwareInventory(
	ctx context.Context,
	schemaVersion uint32,
	inventoryJSON []byte,
	observedAt time.Time,
) error {
	observedAtText, err := utcISOFormat(observedAt, "observed_at")
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.db.ExecContext(
		ctx,
		`INSERT INTO hardware_inventory (
			singleton_key, schema_version, inventory_json, observed_at
		) VALUES (1, ?, ?, ?)
		ON CONFLICT(singleton_key) DO UPDATE SET
			schema_version = excluded.schema_version,
			inventory_json = excluded.inventory_json,
			observed_at = excluded.observed_at`,
		schemaVersion, inventoryJSON, observedAtText,
	); err != nil {
		return fmt.Errorf("could not persist the hardware inventory in %s: %w", s.databasePath, err)
	}
	return nil
}

// LoadHardwareInventory returns the persisted inventory blob, or nil when
// none was ever stored.
func (s *Store) LoadHardwareInventory(ctx context.Context) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var inventoryJSON []byte
	err := s.db.QueryRowContext(
		ctx, "SELECT inventory_json FROM hardware_inventory WHERE singleton_key = 1",
	).Scan(&inventoryJSON)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("could not read the hardware inventory from %s: %w", s.databasePath, err)
	}
	return inventoryJSON, nil
}

func nullableString(value string) any {
	if value == "" {
		return nil
	}
	return value
}

func nullableStringPtr(value *string) any {
	if value == nil {
		return nil
	}
	return *value
}
