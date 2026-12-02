package engines

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/engines/discovery"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/probeevidence"
)

// detectionStub is one fake engine for the detection tests: its Discover
// answers from the table fields, and a nil wait makes it hang so the
// timeout path can be exercised deterministically.
type detectionStub struct {
	engineName string
	version    string
	err        error
	hang       time.Duration
}

func (s *detectionStub) EngineName() string { return s.engineName }

func (s *detectionStub) Discover(ctx context.Context) (discovery.EngineDiscovery, error) {
	if s.hang > 0 {
		select {
		case <-time.After(s.hang):
		case <-ctx.Done():
		}
	}
	if s.err != nil {
		return discovery.EngineDiscovery{}, s.err
	}
	return discovery.EngineDiscovery{
		Command: []string{"/usr/bin/" + s.engineName},
		Version: s.version,
	}, nil
}

func (s *detectionStub) BuildLaunchArguments(
	specArgs []string, port uint32, modelWeightPath, version string,
) []string {
	return nil
}

func (s *detectionStub) EnvironmentVariables(gpuUUIDs []string) map[string]string { return nil }

// The vocabulary: an installed engine is detected with the version it
// reports, an absent one is not detected with the adapter's own reason,
// and the order the caller listed the engines in is the order the
// detections come back in.
func TestDetectEnginesAnswersEveryVerdictInOrder(t *testing.T) {
	providers := []EngineProvider{
		&detectionStub{
			engineName: "INFERENCE_ENGINE_MLX_LM",
			version:    "0.22.0",
		},
		&detectionStub{
			engineName: "INFERENCE_ENGINE_LLAMA_SERVER",
			err:        errFakeAbsent("llama-server"),
		},
		&detectionStub{
			// Detected, but the engine reports no version: still detected,
			// with an empty version spelling.
			engineName: "INFERENCE_ENGINE_OMLX",
		},
	}
	detections := detectEngines(context.Background(), providers)
	if len(detections) != 3 {
		t.Fatalf("detections = %v, want one per provider", detections)
	}
	if detections[0].EngineName != "INFERENCE_ENGINE_MLX_LM" ||
		detections[0].Status != EngineDetectionStatusDetected ||
		detections[0].Version != "0.22.0" ||
		detections[0].Reason != "" {
		t.Fatalf("detected detection = %+v", detections[0])
	}
	if detections[1].Status != EngineDetectionStatusNotDetected ||
		detections[1].Version != "" ||
		detections[1].Reason != "could not find the llama-server engine: the llama-server command is not on PATH" {
		t.Fatalf("not-detected detection = %+v", detections[1])
	}
	if detections[2].Status != EngineDetectionStatusDetected || detections[2].Version != "" {
		t.Fatalf("detected-without-version detection = %+v", detections[2])
	}
}

// A probe that never comes back inside its bound is the defect class: no
// verdict at all, the reason naming the check that did not complete and
// saying it is not an absence — never a silent not-detected.
func TestDetectEnginesReportsATimeoutAsTheDefectItIs(t *testing.T) {
	providers := []EngineProvider{
		&detectionStub{engineName: "INFERENCE_ENGINE_OLLAMA", hang: 30 * time.Second},
	}
	detections := detectEngines(context.Background(), providers)
	if len(detections) != 1 {
		t.Fatalf("detections = %v", detections)
	}
	detection := detections[0]
	if detection.Status != EngineDetectionStatusUnspecified {
		t.Fatalf("status = %q, want the unspecified verdict a wedged probe carries", detection.Status)
	}
	for _, want := range []string{
		"the engine presence check did not complete",
		"exceeded 5 seconds",
		"defect in this node's software",
		"not an absence",
	} {
		if !strings.Contains(detection.Reason, want) {
			t.Fatalf("reason = %q, want it to carry %q", detection.Reason, want)
		}
	}
}

// The wire conversion round-trips the vocabulary: the contract enum names
// map onto the domain statuses and back, so the panel and `onprem-ai-node doctor`
// read the same words the detection wrote.
func TestEngineDetectionRoundTripsTheWire(t *testing.T) {
	for _, detection := range []EngineDetection{
		{EngineName: "INFERENCE_ENGINE_MLX_LM", Status: EngineDetectionStatusDetected, Version: "0.22.0",
			ProbeEvidence: []probeevidence.Evidence{
				{Probe: "locate python3 on this machine's PATH", Output: "/usr/bin/python3"},
				{Probe: `/usr/bin/python3 -c "import mlx_lm; print(getattr(mlx_lm, '__version__', ''))"`, Output: "0.22.0\n"},
			}},
		{EngineName: "INFERENCE_ENGINE_LLAMA_SERVER", Status: EngineDetectionStatusNotDetected,
			Reason: "could not find the llama-server engine: the llama-server command is not on PATH",
			ProbeEvidence: []probeevidence.Evidence{
				{Probe: "locate llama-server on this machine's PATH", Error: "executable file not found in $PATH"},
			}},
		{EngineName: "INFERENCE_ENGINE_OLLAMA", Status: EngineDetectionStatusUnspecified,
			Reason: "the engine presence check did not complete (exceeded 5 seconds)"},
	} {
		roundTripped := engineDetectionFromProtobuf(detection.ToProtobuf())
		if !reflect.DeepEqual(roundTripped, detection) {
			t.Fatalf("round trip = %+v, want %+v", roundTripped, detection)
		}
	}
	if (&EngineDetection{EngineName: "x", Status: EngineDetectionStatusDetected}).ToProtobuf().GetStatus() !=
		platformv1.InferenceEngineDetectionStatus_INFERENCE_ENGINE_DETECTION_STATUS_DETECTED {
		t.Fatal("detected must map onto the wire enum's detected value")
	}
}

// The display names are the one spelling the doctor and the panel render.
func TestEngineDisplayName(t *testing.T) {
	cases := map[string]string{
		"INFERENCE_ENGINE_LLAMA_SERVER": "llama.cpp",
		"INFERENCE_ENGINE_MLX_LM":       "MLX-LM",
		"INFERENCE_ENGINE_OMLX":         "oMLX",
		"INFERENCE_ENGINE_OLLAMA":       "Ollama",
		"INFERENCE_ENGINE_FUTURE":       "INFERENCE_ENGINE_FUTURE",
	}
	for name, want := range cases {
		if got := EngineDisplayName(name); got != want {
			t.Fatalf("EngineDisplayName(%q) = %q, want %q", name, got, want)
		}
	}
}

// The not-detected headline is what was looked for — the engine prefix and
// the next step drop away, because the listing's row already names the
// engine and the verdict, and the complete reason stays one report away.
func TestNotDetectedHeadline(t *testing.T) {
	cases := map[string]string{
		"could not find the llama-server engine: the llama-server command is not on PATH; build or install llama.cpp on this node and put its llama-server command on PATH, then run `onprem-ai-node doctor` to confirm": "the llama-server command is not on PATH",
		"could not find the MLX-LM engine: the mlx_lm package is not installed for this python3: install it on this node":                                                                                                "the mlx_lm package is not installed for this python3",
		// A reason that does not follow the adapters' shape is carried whole
		// rather than mangled.
		"a differently phrased absence": "a differently phrased absence",
	}
	for reason, want := range cases {
		if got := NotDetectedHeadline(reason); got != want {
			t.Fatalf("NotDetectedHeadline(%q) = %q, want %q", reason, got, want)
		}
	}
}

// errFakeAbsent builds an adapter-shaped absence error for the stubs.
func errFakeAbsent(engine string) error {
	return &absentEngineError{engine: engine}
}

type absentEngineError struct{ engine string }

func (e *absentEngineError) Error() string {
	return "could not find the " + e.engine + " engine: the " + e.engine + " command is not on PATH"
}

// The public path must answer: DetectEngines snapshots the registry under
// one lock it releases before probing — an earlier shape called
// RegisteredEngines while still holding that mutex and deadlocked the
// node's startup forever. The watchdog turns any such regression into a
// fast failure instead of a hung suite (or a hung node).
func TestDetectEnginesAnswersOnThePublicPath(t *testing.T) {
	finished := make(chan []EngineDetection, 1)
	go func() { finished <- DetectEngines(context.Background()) }()
	select {
	case detections := <-finished:
		if len(detections) == 0 {
			t.Fatal("DetectEngines() reported no engines; the adapters register at init")
		}
		// Every registered engine answers, whatever this machine's install
		// state: the outcome is machine-dependent, the completeness is not.
		for _, detection := range detections {
			if detection.EngineName == "" || detection.Status == "" {
				t.Fatalf("detection = %+v, want a complete row", detection)
			}
		}
	case <-time.After(15 * time.Second):
		t.Fatal("DetectEngines() did not answer within 15 seconds; the registry snapshot is deadlocked again")
	}
}
