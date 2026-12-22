package pdp

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/strahe/synapse-go/internal/uploadcheck"
)

func TestRestrictedSupportVersion(t *testing.T) {
	for _, tc := range []struct {
		version string
		ok      bool
	}{
		{"1.29.5", true},
		{"1.29.5+mainnet+git_abcdef0_2026-12-15T10:02:00+01:00\n", true},
		{"1.29.10+calibnet", true},
		{"1.30.0", true},
		{"2.0.0", true},
		{"1.29.4+mainnet", false},
		{"1.29.5-rc1+mainnet", false},
		{"1.28.2000", false},
		{"0.9999.5", false},
		{"", false},
		{"1.29", false},
		{"1.29.5.0", false},
		{"1.29.5+", false},
		{"1.29.5 in maintenance", false},
		{"99999999999999999999.0.0", false},
		{"1.29.5+" + strings.Repeat("a", maxVersionResponseBytes), false},
	} {
		t.Run(tc.version, func(t *testing.T) {
			var calls int
			client, err := New("https://provider.example/prefix", WithUserAgent("test-sdk"), WithHTTPClient(&http.Client{
				Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					calls++
					if req.URL.Path != "/prefix/version" || req.Method != http.MethodGet || req.UserAgent() != "test-sdk" {
						t.Fatalf("unexpected probe: %s %s %q", req.Method, req.URL, req.UserAgent())
					}
					w := httptest.NewRecorder()
					_, _ = io.WriteString(w, tc.version)
					return w.Result(), nil
				}),
			}))
			if err != nil {
				t.Fatal(err)
			}
			err = client.CheckRestrictedSupport(t.Context())
			if (tc.ok && err != nil) || (!tc.ok && !errors.Is(err, ErrRestrictedUnsupported)) {
				t.Fatalf("version %q: err=%v want supported=%t", tc.version, err, tc.ok)
			}
			if calls != 1 {
				t.Fatalf("version probes=%d want 1", calls)
			}
		})
	}
}

func TestRestrictedSupportRetryAndRedirect(t *testing.T) {
	var calls int
	client, err := New("https://provider.example", WithHTTPClient(&http.Client{
		Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			calls++
			w := httptest.NewRecorder()
			switch calls {
			case 1:
				w.WriteHeader(http.StatusServiceUnavailable)
			case 2:
				http.Redirect(w, req, "/other", http.StatusFound)
			default:
				t.Fatal("version request followed redirect")
			}
			return w.Result(), nil
		}),
	}))
	if err != nil {
		t.Fatal(err)
	}
	client.retryDelayFn = noRetryDelay
	err = client.CheckRestrictedSupport(t.Context())
	httpErr, ok := errors.AsType[*HTTPError](err)
	if !ok || httpErr.StatusCode != http.StatusFound || calls != 2 {
		t.Fatalf("version probe: err=%v calls=%d want 302 after 2 requests", err, calls)
	}
}

func TestRestrictedSupportCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	client, err := New("https://provider.example", WithHTTPClient(&http.Client{
		Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			cancel()
			return nil, req.Context().Err()
		}),
	}))
	if err != nil {
		t.Fatal(err)
	}
	if err := client.CheckRestrictedSupport(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("version probe: err=%v want context.Canceled", err)
	}
}

func TestRestrictedSupportIsScopedToClient(t *testing.T) {
	var probes int
	newClient := func(version string) *Client {
		t.Helper()
		transport := roundTripperFunc(func(*http.Request) (*http.Response, error) {
			probes++
			rec := httptest.NewRecorder()
			_, _ = rec.WriteString(version)
			return rec.Result(), nil
		})
		client, err := New("https://provider.example", WithHTTPClient(&http.Client{Transport: transport}))
		if err != nil {
			t.Fatal(err)
		}
		return client
	}
	first, second := newClient("1.29.5"), newClient("1.29.4")
	var scope uploadcheck.Scope
	for range 2 {
		if err := first.CheckRestrictedSupport(scope.Request(t.Context())); err != nil {
			t.Fatal(err)
		}
	}
	if probes != 1 {
		t.Fatalf("first client: %d version probes", probes)
	}
	if err := second.CheckRestrictedSupport(scope.Request(t.Context())); !errors.Is(err, ErrRestrictedUnsupported) || probes != 2 {
		t.Fatalf("second client: %d version probes, error=%v", probes, err)
	}
}
