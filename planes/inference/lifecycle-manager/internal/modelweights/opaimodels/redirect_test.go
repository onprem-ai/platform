package opaimodels

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// The client of the direct reads and of the ranged chunk downloads follows
// no redirect, so the headers an access grant names (a credential among
// them, such as the Hugging Face access token for a location on the hub)
// reach the grant's own URL and no location that URL redirects to.
func TestTheDirectReadClientFollowsNoRedirectSoAGrantsHeadersStayWithItsURL(t *testing.T) {
	var elsewhereRequests atomic.Int64
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		elsewhereRequests.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer elsewhere.Close()
	granted := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, elsewhere.URL+"/bytes", http.StatusFound)
	}))
	defer granted.Close()

	request, err := http.NewRequestWithContext(context.Background(), http.MethodGet, granted.URL+"/file", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer ___probe___not_a_token")
	response, err := NewHTTPClient(time.Minute, nil).Do(request)
	if err != nil {
		t.Fatalf("Do() error = %v", err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusFound {
		t.Fatalf("status = %d, want the redirect itself (302), not the answer of the location it names", response.StatusCode)
	}
	if count := elsewhereRequests.Load(); count != 0 {
		t.Fatalf("the redirect's location answered %d requests, want none: the grant's headers are for its own URL", count)
	}
}
