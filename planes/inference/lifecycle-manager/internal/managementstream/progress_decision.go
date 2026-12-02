package managementstream

import platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"

// progressHistory is owned by one reporting loop. observe is synchronous:
// it consumes values and returns the required effects, without creating IDs,
// reading time, observing providers, or sending anything over a connection.
type progressHistory struct {
	transfers            map[string][]byte
	replicas             map[string][]byte
	resourcesFingerprint string
	known                bool
}

type progressChanges struct {
	transfers []*platformv1.TransferProgress
	replicas  []*platformv1.InferenceServiceReplicaStatus
	snapshot  bool
}

func (h *progressHistory) observe(observation WorkloadObservation) progressChanges {
	var changes progressChanges
	transfers := make(map[string][]byte, len(observation.Transfers))
	for _, transfer := range observation.Transfers {
		comparable := comparableTransfer(transfer)
		transfers[transfer.GetTransferId()] = comparable
		if previous, seen := h.transfers[transfer.GetTransferId()]; !seen || !bytesEqual(previous, comparable) {
			changes.transfers = append(changes.transfers, transfer)
		}
	}
	replicas := make(map[string][]byte, len(observation.Replicas))
	for _, replica := range observation.Replicas {
		comparable := deterministicMarshal(replica)
		replicas[replica.GetInferenceServiceReplicaId()] = comparable
		if previous, seen := h.replicas[replica.GetInferenceServiceReplicaId()]; !seen || !bytesEqual(previous, comparable) {
			changes.replicas = append(changes.replicas, replica)
		}
	}
	fingerprint := resourcesFingerprintOf(observation)
	changes.snapshot = h.known && (fingerprint != h.resourcesFingerprint || !sameKeySet(replicas, h.replicas))
	h.transfers, h.replicas = transfers, replicas
	h.resourcesFingerprint, h.known = fingerprint, true
	return changes
}
