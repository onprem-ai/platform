// Package publicaddress learns the address the internet sees for this
// inference node's egress.
//
// Behind NAT neither this node nor the control plane can see that address;
// only a server on the far side can. The license server is that far side: the
// node already reaches it for its software updates, so asking it adds no new
// external dependency, and an air-gapped node simply never has an answer. The
// node asks `GET <license server>/v1/network/get-source-address`, keeps the
// latest answer with the time it arrived, and reports it in every snapshot.
//
// The address is diagnostic. Nothing connects to it: inference nodes dial
// out, and API clients connect to the control plane.
package publicaddress

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/redaction"
)

// sourceAddressPath is the license server's echo endpoint: it answers the
// caller's own source address and nothing else.
const sourceAddressPath = "/v1/network/get-source-address"

// defaultInterval is how often the node asks again. Dynamic ISP addresses
// rebind; a quarter of an hour keeps the report current without making the
// license server a hot path.
const defaultInterval = 15 * time.Minute

// requestTimeout bounds one question: the answer is a few bytes.
const requestTimeout = 10 * time.Second

// RequestTimeout bounds one question to the license server, for a caller
// that builds the HTTP client (the node builds it over its forward proxy).
const RequestTimeout = requestTimeout

// maxResponseBytes bounds what the node reads from the answer.
const maxResponseBytes = 4096

// maxErrorDetailRunes bounds the response detail kept in an error.
const maxErrorDetailRunes = 512

// sourceAddressResponse is the echo endpoint's answer.
type sourceAddressResponse struct {
	SourceAddress string `json:"source_address"`
}

// observation is one answer: the address and when it arrived.
type observation struct {
	Address    netip.Addr
	ObservedAt time.Time
}

// Observer asks the license server for this node's source address on an
// interval and keeps the latest answer.
type Observer struct {
	baseURL    string
	httpClient *http.Client
	interval   time.Duration
	now        func() time.Time
	log        *slog.Logger

	mu     sync.Mutex
	latest *observation
	// lastError is the previous failure's text, so a failure that repeats
	// every interval (an air-gapped node) is logged once, not forever.
	lastError string
}

// New builds an observer against the license server at baseURL. A nil HTTP
// client uses one with the request timeout; a nil logger discards output.
func New(baseURL string, httpClient *http.Client, logger *slog.Logger) *Observer {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: requestTimeout}
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &Observer{
		baseURL:    strings.TrimRight(baseURL, "/"),
		httpClient: httpClient,
		interval:   defaultInterval,
		now:        time.Now,
		log:        logger,
	}
}

// Run asks once immediately and then every interval until ctx ends.
func (o *Observer) Run(ctx context.Context) {
	ticker := time.NewTicker(o.interval)
	defer ticker.Stop()
	for {
		o.observeOnce(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// ObservedPublicAddress is the latest answer in its contract shape, or nil
// when the node has had none since it started. A failed question keeps the
// previous answer: its observed_at already says how old it is.
func (o *Observer) ObservedPublicAddress() *platformv1.ObservedPublicAddress {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.latest == nil {
		return nil
	}
	return &platformv1.ObservedPublicAddress{
		Address:    o.latest.Address.String(),
		ObservedAt: timestamppb.New(o.latest.ObservedAt),
	}
}

func (o *Observer) observeOnce(ctx context.Context) {
	address, err := o.ask(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		o.recordFailure(ctx, err)
		return
	}
	o.mu.Lock()
	previous := o.latest
	recovered := o.lastError != ""
	o.latest = &observation{Address: address, ObservedAt: o.now()}
	o.lastError = ""
	o.mu.Unlock()
	if previous == nil || previous.Address != address || recovered {
		o.log.InfoContext(ctx, "the license server observed this inference node's public address",
			"public_address", address.String())
	}
}

func (o *Observer) recordFailure(ctx context.Context, err error) {
	message := err.Error()
	o.mu.Lock()
	repeated := o.lastError == message
	o.lastError = message
	o.mu.Unlock()
	if repeated {
		return
	}
	// Expected on an air-gapped node or behind a license server mirror: the
	// Servers page then shows the public address as not observed, and nothing
	// else depends on it.
	o.log.WarnContext(ctx,
		"could not learn this inference node's public address from the license server; "+
			"the Servers page shows it as not observed until an answer arrives",
		"license_server", o.baseURL,
		"error", message)
}

// ask asks the license server once for this node's source address.
func (o *Observer) ask(ctx context.Context) (netip.Addr, error) {
	endpoint := o.baseURL + sourceAddressPath
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return netip.Addr{}, fmt.Errorf("could not build the request to %s: %w", endpoint, err)
	}
	request.Header.Set("Accept", "application/json")
	response, err := o.httpClient.Do(request)
	if err != nil {
		return netip.Addr{}, fmt.Errorf("could not reach %s: %s", endpoint,
			redaction.RedactSensitiveText(err.Error(), maxErrorDetailRunes))
	}
	defer func() { _ = response.Body.Close() }()
	body, readErr := io.ReadAll(io.LimitReader(response.Body, maxResponseBytes))
	if response.StatusCode != http.StatusOK {
		detail := strings.TrimSpace(string(body))
		if readErr != nil {
			detail = "the response body could not be read: " + readErr.Error()
		}
		return netip.Addr{}, fmt.Errorf("%s answered HTTP %d: %s", endpoint, response.StatusCode,
			redaction.RedactSensitiveText(detail, maxErrorDetailRunes))
	}
	if readErr != nil {
		return netip.Addr{}, fmt.Errorf("could not read the answer from %s: %w", endpoint, readErr)
	}
	var answer sourceAddressResponse
	if err := json.Unmarshal(body, &answer); err != nil {
		return netip.Addr{}, fmt.Errorf("%s answered something that is not the expected JSON object: %w (%s)",
			endpoint, err, redaction.RedactSensitiveText(string(body), maxErrorDetailRunes))
	}
	if answer.SourceAddress == "" {
		return netip.Addr{}, errors.New(endpoint + " answered without a source_address")
	}
	address, err := netip.ParseAddr(strings.TrimSpace(answer.SourceAddress))
	if err != nil {
		return netip.Addr{}, fmt.Errorf("%s answered a source_address that is not an IP address: %w", endpoint, err)
	}
	// An IPv4 client seen by a dual-stack server: the address the operator knows.
	address = address.Unmap()
	if !isPublic(address) {
		// A far-side server seeing a private, loopback, or link-local source
		// is seeing its own reverse proxy, not this node: the address would
		// read the same for every node, so it is refused rather than shown.
		return netip.Addr{}, fmt.Errorf("%s answered %s, which is not a public address: the license server "+
			"is reporting its own proxy instead of this node's connection, so this node's public address "+
			"cannot be observed until the license server is configured to trust that proxy", endpoint, address)
	}
	return address, nil
}

// isPublic reports whether an address is one the internet could have seen
// as a source: global unicast and none of the private, shared, or
// documentation-free local ranges.
func isPublic(address netip.Addr) bool {
	return address.IsGlobalUnicast() && !address.IsPrivate() && !sharedAddressSpace.Contains(address)
}

// sharedAddressSpace is RFC 6598's carrier-grade NAT range: never a source
// the internet sees.
var sharedAddressSpace = netip.MustParsePrefix("100.64.0.0/10")
