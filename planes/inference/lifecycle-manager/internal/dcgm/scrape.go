// The DCGM exporter scrape: fetch the exporter's Prometheus exposition on
// the loopback port, parse the device-health metric families it emits, and
// derive health events from them. The families and their meanings are
// described in docs/architecture/gpu-observability.md ("Device health: NVML
// counters and the DCGM exporter"): the counter set the manager's
// own counters file carries emits row remapping, PCIe replay, and memory
// temperature unconditionally, the four NVLink error counters on the cards
// that have NVLink (the exporter omits them elsewhere), and XID errors and
// the ECC counters appear when the card and counter set expose them — a
// family the exporter does not emit is absent, never zero-for-unsampled, so
// an event can only fire on a value the exporter actually stated.

package dcgm

import (
	"fmt"
	"strconv"
	"strings"
)

// The metric families the scraper evaluates, with their event rules. Every
// family name is DCGM's own, verbatim from the exporter's exposition.
const (
	familyXIDErrors                 = "DCGM_FI_DEV_XID_ERRORS"
	familyCorrectableRemappedRows   = "DCGM_FI_DEV_CORRECTABLE_REMAPPED_ROWS"
	familyUncorrectableRemappedRows = "DCGM_FI_DEV_UNCORRECTABLE_REMAPPED_ROWS"
	familyRowRemapFailure           = "DCGM_FI_DEV_ROW_REMAP_FAILURE"
	familyPCIeReplayCounter         = "DCGM_FI_DEV_PCIE_REPLAY_COUNTER"
	familyNvlinkCRCFlitErrors       = "DCGM_FI_DEV_NVLINK_CRC_FLIT_ERROR_COUNT_TOTAL"
	familyNvlinkCRCDataErrors       = "DCGM_FI_DEV_NVLINK_CRC_DATA_ERROR_COUNT_TOTAL"
	familyNvlinkReplayErrors        = "DCGM_FI_DEV_NVLINK_REPLAY_ERROR_COUNT_TOTAL"
	familyNvlinkRecoveryErrors      = "DCGM_FI_DEV_NVLINK_RECOVERY_ERROR_COUNT_TOTAL"
	familyMemoryTemp                = "DCGM_FI_DEV_MEMORY_TEMP"
	familyPCIeTransmitBytes         = "DCGM_FI_PROF_PCIE_TX_BYTES"
	familyPCIeReceiveBytes          = "DCGM_FI_PROF_PCIE_RX_BYTES"
	familyNvlinkBandwidthTotal      = "DCGM_FI_DEV_NVLINK_BANDWIDTH_TOTAL"
	familyEccCorrectedVolatile      = "DCGM_FI_DEV_ECC_SBE_VOL_TOTAL"
	familyEccUncorrectedVolatile    = "DCGM_FI_DEV_ECC_DBE_VOL_TOTAL"
	familyPowerViolation            = "DCGM_FI_DEV_POWER_VIOLATION"
	familyThermalViolation          = "DCGM_FI_DEV_THERMAL_VIOLATION"
)

// healthRule is one family's event rule.
type healthRule struct {
	// family is the metric family name in the exposition.
	family string
	// eventKind is the health event's kind, the one vocabulary the audit
	// ledger and the error reports carry.
	eventKind string
	// level says the value is a level, not a counter: an event fires when
	// it is nonzero and different from the last-seen value (XID errors carry
	// the last error code; a row-remap failure is a flag). Counter values
	// fire only when they grow.
	level bool
	// report says the event writes an error report beside its audit ledger
	// row: the device-failure classes an operator needs the package for.
	report bool
}

// healthRules is every family the scraper evaluates, in evaluation order.
// The four NVLink error counters are counter rules in the PCIe replay's
// own class — audit ledger rows, never error reports, because the Xid path
// owns the device-failure reports a degraded link eventually produces.
var healthRules = []healthRule{
	{familyXIDErrors, "xid-error", true, true},
	{familyRowRemapFailure, "row-remap-failure", true, true},
	{familyUncorrectableRemappedRows, "uncorrectable-row-remap", false, true},
	{familyEccUncorrectedVolatile, "uncorrectable-ecc", false, true},
	{familyCorrectableRemappedRows, "correctable-row-remap", false, false},
	{familyEccCorrectedVolatile, "correctable-ecc", false, false},
	{familyPCIeReplayCounter, "pcie-replay", false, false},
	{familyNvlinkCRCFlitErrors, "nvlink-crc-flit-error", false, false},
	{familyNvlinkCRCDataErrors, "nvlink-crc-data-error", false, false},
	{familyNvlinkReplayErrors, "nvlink-replay-error", false, false},
	{familyNvlinkRecoveryErrors, "nvlink-recovery-error", false, false},
	{familyPowerViolation, "power-violation", false, false},
	{familyThermalViolation, "thermal-violation", false, false},
}

// passiveFamilies are the families the scraper keeps as samples but never
// derives events from. DCGM_FI_DEV_MEMORY_TEMP is a point-in-time reading,
// not a health signal: it feeds the metrics exposition's series, where the
// fleet's own alert rule watches it, and no threshold belongs in this
// node's event rules. The PCIe and NVLink throughput families are rates the
// exporter already collects (the counters file has them on): kept only for
// the metrics store, for debugging and benchmarks, never for an event.
var passiveFamilies = []string{familyMemoryTemp, familyPCIeTransmitBytes, familyPCIeReceiveBytes, familyNvlinkBandwidthTotal}

// deviceSample is one device's health samples from one scrape: the device's
// identity from the exposition's labels and the values of every consumed
// family (event rule or passive) the exporter stated.
type deviceSample struct {
	// GPUUUID is the exposition's UUID label, the same identity the node's
	// own NVML reads carry.
	GPUUUID string
	// GPU is the exposition's gpu label (the device index) and ModelName
	// its modelName label, for the events' operator-facing text.
	GPU       string
	ModelName string
	// Values maps each stated family to its stated value.
	Values map[string]float64
}

// expositionDrops says what one exposition body could not contribute, in
// two classes that mean different things:
//
//   - count and first: the degradations. A line that does not parse, or a
//     consumed family's line without a device identity, is the shape of an
//     exporter that broke its exposition; every one is counted and the
//     first kept as a sample, enough to see the degradation without
//     pasting the whole body into a log.
//   - unconsumedFamilies: the well-formed lines of families this node does
//     not read. The exporter's counters file deliberately keeps the image's
//     default counter set (counters.go), so a healthy exposition always
//     carries them; they are not a degradation, and counting them as one
//     made the warning fire on every scrape of a healthy node, hiding the
//     degradation it exists to show (#127). The set of family names is kept
//     so a change in it is still visible.
type expositionDrops struct {
	count              int
	first              string
	unconsumedFamilies map[string]bool
}

// ParseExposition parses one Prometheus exposition body into the devices'
// health samples. Only the families the scraper consumes are kept — the
// event rules' families and the passive ones the metrics exposition renders
// — and a family the exporter did not state is absent from Values, which is
// what keeps an event from firing on a family the card does not expose.
// Lines that cannot be parsed, or that carry no device identity, are
// counted and sampled, never dropped silently: an exporter that degrades
// its exposition shape once produced a quietly empty health snapshot, and
// an operator saw healthy GPUs where the scrape had read nothing.
func parseExposition(body string) ([]deviceSample, expositionDrops) {
	dropped := expositionDrops{unconsumedFamilies: map[string]bool{}}
	knownFamilies := map[string]bool{}
	for _, rule := range healthRules {
		knownFamilies[rule.family] = true
	}
	for _, family := range passiveFamilies {
		knownFamilies[family] = true
	}
	devices := map[string]*deviceSample{}
	order := []string{}
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		name, labels, value, ok := parseMetricLine(line)
		if !ok {
			dropped.count++
			if dropped.first == "" {
				dropped.first = line
			}
			continue
		}
		if !knownFamilies[name] {
			// Well-formed, of a family this node does not read: not a
			// degradation (see expositionDrops).
			dropped.unconsumedFamilies[name] = true
			continue
		}
		uuid := labels["UUID"]
		if uuid == "" {
			uuid = labels["uuid"]
		}
		if uuid == "" {
			// A health family without a device identity cannot be
			// attributed to a GPU; skipping it keeps events honest rather
			// than pinning a hardware failure on "some GPU" — counted, so
			// a label rename in the exporter is visible, not silent.
			dropped.count++
			if dropped.first == "" {
				dropped.first = line
			}
			continue
		}
		sample, seen := devices[uuid]
		if !seen {
			sample = &deviceSample{
				GPUUUID:   uuid,
				GPU:       labels["gpu"],
				ModelName: labels["modelName"],
				Values:    map[string]float64{},
			}
			devices[uuid] = sample
			order = append(order, uuid)
		}
		sample.Values[name] = value
	}
	result := make([]deviceSample, 0, len(order))
	for _, uuid := range order {
		result = append(result, *devices[uuid])
	}
	return result, dropped
}

// parseMetricLine parses one exposition line:
// `DCGM_FI_DEV_GPU_TEMP{gpu="0",UUID="GPU-…",modelName="…"}  42`.
func parseMetricLine(line string) (name string, labels map[string]string, value float64, ok bool) {
	openBrace := strings.IndexByte(line, '{')
	var labelText string
	if openBrace >= 0 {
		closeBrace := strings.LastIndexByte(line, '}')
		if closeBrace < openBrace {
			return "", nil, 0, false
		}
		name = line[:openBrace]
		labelText = line[openBrace+1 : closeBrace]
	} else {
		// A family with no labels: everything before the value is the name.
		fields := strings.Fields(line)
		if len(fields) != 2 {
			return "", nil, 0, false
		}
		name = fields[0]
	}
	labels = parseLabels(labelText)
	// The value is the text after the label block (or the name), one field.
	valueText := line
	if openBrace >= 0 {
		valueText = line[strings.LastIndexByte(line, '}')+1:]
	}
	valueFields := strings.Fields(valueText)
	if len(valueFields) == 0 {
		return "", nil, 0, false
	}
	parsed, err := strconv.ParseFloat(valueFields[0], 64)
	if err != nil {
		return "", nil, 0, false
	}
	return name, labels, parsed, true
}

// parseLabels parses `gpu="0",UUID="GPU-…"` into its keys and values.
func parseLabels(text string) map[string]string {
	labels := map[string]string{}
	for _, pair := range strings.Split(text, ",") {
		pair = strings.TrimSpace(pair)
		if pair == "" {
			continue
		}
		equals := strings.IndexByte(pair, '=')
		if equals < 0 {
			continue
		}
		key := strings.TrimSpace(pair[:equals])
		value := strings.TrimSpace(pair[equals+1:])
		if len(value) >= 2 && value[0] == '"' && value[len(value)-1] == '"' {
			value = value[1 : len(value)-1]
		}
		labels[key] = value
	}
	return labels
}

// healthEvent is one device health event derived from one scrape: what
// happened, on which GPU, and the value that fired it.
type healthEvent struct {
	// Kind is the event kind from the rule ("xid-error", ...).
	Kind string
	// GPUUUID is the GPU the event is about.
	GPUUUID string
	// GPU and ModelName identify the GPU in operator-facing text.
	GPU       string
	ModelName string
	// Family is the metric family that fired, and Value its stated value.
	Family string
	Value  float64
	// Report says the event's class writes an error report beside its
	// audit ledger row.
	Report bool
}

// Message is the event's operator-facing text: what the GPU reported, in
// operator terms, with the next step. Every class is an operator-action
// class — a failing GPU is serviced or replaced, a degraded link is
// reseated — so the text says what to do, never a code alone.
func (e healthEvent) Message() string {
	device := e.ModelName
	if device == "" {
		device = "GPU " + e.GPU
	}
	switch e.Kind {
	case "xid-error":
		return fmt.Sprintf(
			"the GPU (%s, %s) reported a driver error (XID %d). The GPU stopped answering one of "+
				"the driver's commands. Save this error report's package, then check NVIDIA's XID "+
				"documentation for code %d: some codes ask for a driver or configuration fix, "+
				"others mean the card must be serviced or replaced",
			device, e.GPUUUID, int(e.Value), int(e.Value))
	case "row-remap-failure":
		return fmt.Sprintf(
			"the GPU (%s, %s) ran out of spare rows to remap its failing memory: the memory "+
				"fault can no longer be contained and the card must be serviced or replaced. "+
				"Save this error report's package for the hardware case",
			device, e.GPUUUID)
	case "uncorrectable-row-remap":
		return fmt.Sprintf(
			"the GPU (%s, %s) has %d memory row(s) remapped after uncorrectable memory errors: "+
				"the card keeps working but its memory is failing. Plan to service or replace "+
				"it, and save this error report's package for the hardware case",
			device, e.GPUUUID, int(e.Value))
	case "uncorrectable-ecc":
		return fmt.Sprintf(
			"the GPU (%s, %s) reported %d uncorrectable memory error(s): its memory is failing. "+
				"Plan to service or replace the card, and save this error report's package for "+
				"the hardware case",
			device, e.GPUUUID, int(e.Value))
	case "correctable-row-remap":
		return fmt.Sprintf(
			"the GPU (%s, %s) remapped %d memory row(s) after correctable memory errors: the "+
				"card keeps working. Watch for growth: uncorrectable errors or a remap "+
				"failure are the replacement signal",
			device, e.GPUUUID, int(e.Value))
	case "correctable-ecc":
		return fmt.Sprintf(
			"the GPU (%s, %s) corrected %d memory error(s): the card keeps working. Watch for "+
				"growth: uncorrectable errors are the replacement signal",
			device, e.GPUUUID, int(e.Value))
	case "pcie-replay":
		return fmt.Sprintf(
			"the GPU (%s, %s) is replaying PCIe transactions (link errors rising): the link "+
				"between the card and this machine's bus is degraded. Reseat the card and check "+
				"any riser or cable; if the errors keep rising, the card or the slot is failing",
			device, e.GPUUUID)
	case "nvlink-crc-flit-error":
		return fmt.Sprintf(
			"the GPU (%s, %s) is logging NVLink flow-control CRC errors (link errors rising): "+
				"the NVLink fabric links between this card and its peers are degraded. Check "+
				"the NVLink cabling, bridge, or switch the machine's maintenance guide covers; "+
				"if the errors keep rising, the card or its NVLink link hardware is failing",
			device, e.GPUUUID)
	case "nvlink-crc-data-error":
		return fmt.Sprintf(
			"the GPU (%s, %s) is logging NVLink data CRC errors (link errors rising): the data "+
				"crossing its NVLink fabric links is arriving corrupted. Check the NVLink "+
				"cabling, bridge, or switch the machine's maintenance guide covers; if the "+
				"errors keep rising, the card or its NVLink link hardware is failing",
			device, e.GPUUUID)
	case "nvlink-replay-error":
		return fmt.Sprintf(
			"the GPU (%s, %s) is replaying NVLink transactions (retries rising): its NVLink "+
				"links are correcting errors and re-sending, the early stage of link "+
				"degradation. Watch whether the count keeps rising together with the CRC "+
				"error counts; when it does, run the NVLink hardware check the machine's "+
				"maintenance guide covers",
			device, e.GPUUUID)
	case "nvlink-recovery-error":
		return fmt.Sprintf(
			"the GPU (%s, %s) is retraining its NVLink links (recoveries rising): a link "+
				"dropped and came back. One recovery after maintenance is expected; a rising "+
				"count means the NVLink hardware is degrading; run the NVLink hardware check "+
				"the machine's maintenance guide covers",
			device, e.GPUUUID)
	case "power-violation":
		return fmt.Sprintf(
			"the GPU (%s, %s) spent time throttled at its power limit (power violation time is "+
				"rising). This is normal under sustained load; if workloads are slower than "+
				"expected, raise the card's power limit or cool the machine",
			device, e.GPUUUID)
	case "thermal-violation":
		return fmt.Sprintf(
			"the GPU (%s, %s) spent time thermally throttled (thermal violation time is "+
				"rising). The card is running hot: check this machine's airflow and the card's "+
				"fan, and clean dust if it has accumulated",
			device, e.GPUUUID)
	default:
		return fmt.Sprintf(
			"the GPU (%s, %s) reported a health event (%s = %v)",
			device, e.GPUUUID, e.Family, e.Value)
	}
}

// deriveHealthEvents evaluates one scrape's samples against the rules and
// the last-seen values: a level rule fires when its value is nonzero and
// changed, a counter rule fires when its value grew. Events are returned in
// rule order, device by device in exposition order.
func deriveHealthEvents(samples []deviceSample, lastSeen map[string]float64) (events []healthEvent, nextSeen map[string]float64) {
	if lastSeen == nil {
		lastSeen = map[string]float64{}
	}
	nextSeen = map[string]float64{}
	// Seed the next last-seen with everything currently stated, so a family
	// that stops being emitted also stops counting as "same as last time".
	for _, sample := range samples {
		for family, value := range sample.Values {
			nextSeen[sample.GPUUUID+"\x00"+family] = value
		}
	}
	for _, sample := range samples {
		for _, rule := range healthRules {
			value, stated := sample.Values[rule.family]
			if !stated {
				continue
			}
			key := sample.GPUUUID + "\x00" + rule.family
			previous := lastSeen[key]
			fired := false
			if rule.level {
				fired = value != 0 && value != previous
			} else {
				fired = value > previous
			}
			if !fired {
				continue
			}
			events = append(events, healthEvent{
				Kind:      rule.eventKind,
				GPUUUID:   sample.GPUUUID,
				GPU:       sample.GPU,
				ModelName: sample.ModelName,
				Family:    rule.family,
				Value:     value,
				Report:    rule.report,
			})
		}
	}
	return events, nextSeen
}
