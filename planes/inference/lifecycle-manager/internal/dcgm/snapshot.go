// The DCGM health snapshot: the exporter's latest per-GPU values as the
// metrics exposition consumes them. The scrape path derives events from the
// values; this file is the second consumer of the same values — the
// lifecycle manager's own exposition renders them as series, so a fleet
// alert rule in the control plane's central VictoriaMetrics evaluates what
// the node's audit trail already records. The seam is pull-shaped: the
// exposition asks once per /metrics scrape and the manager answers from
// under its mutex.

package dcgm

// HealthSnapshot is the manager's latest per-GPU health values and the last
// scrape's outcome — what the metrics exposition renders the DCGM families
// from. Samples are the devices the most recent successful scrape carried,
// so a GPU the exporter stopped carrying is absent from the snapshot:
// absent, never zero, the same rule the exporter's own exposition follows.
type HealthSnapshot struct {
	// ScrapeSucceeded says the most recent scrape answered: true means the
	// samples are that scrape's; false means it failed and the samples are
	// the last successful scrape's — the values stay, and the exposition
	// renders reachability 0 from this flag.
	ScrapeSucceeded bool
	// Samples are the per-GPU samples of the most recent successful
	// scrape, in exposition order.
	Samples []GPUHealthSample
}

// GPUHealthSample is one GPU's health values from the exporter's
// exposition. The carried families are the ones the metrics exposition
// renders; a family the exporter did not state for the card is nil —
// absent, never zero — exactly as the exposition carried it.
type GPUHealthSample struct {
	// GPUUUID is the exposition's UUID label, the same identity the node's
	// own NVML reads carry.
	GPUUUID string
	// ModelName is the exposition's modelName label, the series' model
	// label.
	ModelName string
	// XIDErrorCode is the last stated DCGM_FI_DEV_XID_ERRORS value (the
	// last Xid error code); nil when the exposition did not carry the
	// family for this GPU.
	XIDErrorCode *float64
	// PCIeReplayCounter is the last stated DCGM_FI_DEV_PCIE_REPLAY_COUNTER
	// value; nil when the exposition did not carry the family for this GPU.
	PCIeReplayCounter *float64
	// NvlinkCRCFlitErrors is the last stated
	// DCGM_FI_DEV_NVLINK_CRC_FLIT_ERROR_COUNT_TOTAL value; nil when the
	// exposition did not carry the family for this GPU — a card without
	// NVLink never states it.
	NvlinkCRCFlitErrors *float64
	// NvlinkCRCDataErrors is the last stated
	// DCGM_FI_DEV_NVLINK_CRC_DATA_ERROR_COUNT_TOTAL value; nil when the
	// exposition did not carry the family for this GPU.
	NvlinkCRCDataErrors *float64
	// NvlinkReplayErrors is the last stated
	// DCGM_FI_DEV_NVLINK_REPLAY_ERROR_COUNT_TOTAL value; nil when the
	// exposition did not carry the family for this GPU.
	NvlinkReplayErrors *float64
	// NvlinkRecoveryErrors is the last stated
	// DCGM_FI_DEV_NVLINK_RECOVERY_ERROR_COUNT_TOTAL value; nil when the
	// exposition did not carry the family for this GPU.
	NvlinkRecoveryErrors *float64
	// MemoryTempCelsius is the last stated DCGM_FI_DEV_MEMORY_TEMP value;
	// nil when the exposition did not carry the family for this GPU.
	MemoryTempCelsius *float64
	// PCIeTransmitBytesPerSecond and PCIeReceiveBytesPerSecond are the last
	// stated DCGM_FI_PROF_PCIE_TX_BYTES and _RX_BYTES: the GPU's PCIe
	// throughput, headers included, averaged over DCGM's own interval. Nil
	// when the exposition did not carry them (profiling unavailable).
	PCIeTransmitBytesPerSecond *float64
	PCIeReceiveBytesPerSecond  *float64
	// NvlinkBytesPerSecond is DCGM_FI_DEV_NVLINK_BANDWIDTH_TOTAL in bytes per
	// second: transmit and receive over every link together. DCGM states it
	// as KiB/s divided by 1000 (dcgm-exporter#658), a rate despite the
	// field's name; nil on a GPU without NVLink.
	NvlinkBytesPerSecond *float64
}

// nvlinkBandwidthUnitBytes is the bytes per second in one unit of
// DCGM_FI_DEV_NVLINK_BANDWIDTH_TOTAL, which DCGM computes as KiB/s / 1000.
const nvlinkBandwidthUnitBytes = 1024 * 1000

// HealthSnapshot returns the latest per-GPU health values and the last
// scrape's outcome, converted under the manager's mutex so the caller reads
// one consistent point-in-time answer. The returned samples share no state
// with the manager: every value is a fresh copy, so the caller may hold the
// snapshot while the scrape loop moves on.
func (m *Manager) HealthSnapshot() HealthSnapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	snapshot := HealthSnapshot{ScrapeSucceeded: m.lastScrapeSucceeded}
	for _, sample := range m.healthSamples {
		health := GPUHealthSample{GPUUUID: sample.GPUUUID, ModelName: sample.ModelName}
		if value, stated := sample.Values[familyXIDErrors]; stated {
			health.XIDErrorCode = &value
		}
		if value, stated := sample.Values[familyPCIeReplayCounter]; stated {
			health.PCIeReplayCounter = &value
		}
		if value, stated := sample.Values[familyNvlinkCRCFlitErrors]; stated {
			health.NvlinkCRCFlitErrors = &value
		}
		if value, stated := sample.Values[familyNvlinkCRCDataErrors]; stated {
			health.NvlinkCRCDataErrors = &value
		}
		if value, stated := sample.Values[familyNvlinkReplayErrors]; stated {
			health.NvlinkReplayErrors = &value
		}
		if value, stated := sample.Values[familyNvlinkRecoveryErrors]; stated {
			health.NvlinkRecoveryErrors = &value
		}
		if value, stated := sample.Values[familyMemoryTemp]; stated {
			health.MemoryTempCelsius = &value
		}
		if value, stated := sample.Values[familyPCIeTransmitBytes]; stated {
			health.PCIeTransmitBytesPerSecond = &value
		}
		if value, stated := sample.Values[familyPCIeReceiveBytes]; stated {
			health.PCIeReceiveBytesPerSecond = &value
		}
		if value, stated := sample.Values[familyNvlinkBandwidthTotal]; stated {
			bytesPerSecond := value * nvlinkBandwidthUnitBytes
			health.NvlinkBytesPerSecond = &bytesPerSecond
		}
		snapshot.Samples = append(snapshot.Samples, health)
	}
	return snapshot
}
