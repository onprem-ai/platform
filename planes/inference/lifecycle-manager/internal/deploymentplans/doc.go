// Package deploymentplans is where this inference node keeps the deployment
// plans its replicas run: one directory per plan, content-addressed by the
// plan's tree digest, under <data directory>/deployment-plans/.
//
// A plan arrives one file at a time over the file transfer (a ByteStream Read
// the control plane asked for), each file into the plan's staging directory,
// .staging/<deployment_plan_digest>/, where it is committed only when its
// size and SHA-256 are the ones the control plane announced; bytes that
// differ are deleted, never kept. A replica waiting for its plan promotes it:
// once every file the replica's DeploymentPlanReference lists is staged and
// verified, the staging directory is renamed to the plan's own directory in
// one step, so a plan directory either holds the whole plan or does not
// exist. The node reports the plan directories it holds in its snapshot, and
// the control plane requests the files of any desired plan it does not.
//
// The reference itself is checked before any byte is fetched: its tree
// digest is recomputed from the listed paths and SHA-256 values, so a file
// list that does not add up to the digest it claims is refused outright.
// Every file is verified again whenever a held plan is opened to run, so
// corruption on disk is found before a container reads it.
package deploymentplans
