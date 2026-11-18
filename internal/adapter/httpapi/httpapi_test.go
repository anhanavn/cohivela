package httpapi

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/anhanavn/cohivela/internal/adapter/httpapi/httpapitest"
	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/platform/ids"
)

func TestDiscoverIssuerSeparatesAnIssuerThatIsDownFromADocumentThatCannotBeUsed(t *testing.T) {
	t.Parallel()
	down := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "down", http.StatusServiceUnavailable) })
	tests := []struct {
		name     string
		setup    func(iss *httpapitest.Issuer)
		wantKind errs.Kind // "" is success
		detail   map[string]string
	}{
		{"a usable document", func(*httpapitest.Issuer) {}, "", nil},
		{"the issuer answers 503", func(iss *httpapitest.Issuer) { iss.Override(httpapitest.DiscoveryPath, down) }, errs.Unavailable,
			map[string]string{"rule": "issuer_unavailable", "reason": "http_status"}},
		{"a document of another issuer", func(iss *httpapitest.Issuer) {
			iss.SetDiscovery(func(doc map[string]any) { doc["issuer"] = "https://other.example" })
		}, errs.Invalid, map[string]string{"variable": "COHIVELA_OIDC_ISSUER", "rule": "issuer_mismatch"}},
		{"a document with no algorithm Cohivela accepts", func(iss *httpapitest.Issuer) {
			iss.SetDiscovery(func(doc map[string]any) { doc["id_token_signing_alg_values_supported"] = []string{"HS256"} })
		}, errs.Invalid, map[string]string{"variable": "COHIVELA_OIDC_ISSUER", "rule": "no_allowed_algorithm"}},
		{"a jwks_uri that is not https", func(iss *httpapitest.Issuer) {
			iss.SetDiscovery(func(doc map[string]any) { doc["jwks_uri"] = "http://keys.example/jwks" })
		}, errs.Invalid, map[string]string{"variable": "COHIVELA_OIDC_ISSUER", "rule": "jwks_uri_invalid"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			iss := httpapitest.NewIssuer(t)
			tt.setup(iss)
			x := New(t.Context(), Options{
				Logger: discardLogger(), Clock: newManualClock(), IDs: ids.UUIDv7{},
				OIDCIssuer: iss.URL(), OIDCClientID: iss.ClientID, OIDCTransport: iss.Transport(),
			})
			err := x.DiscoverIssuer(oidcCtx(t))
			if tt.wantKind == "" {
				if err != nil {
					t.Fatalf("DiscoverIssuer = %v, want nil", err)
				}
				return
			}
			e, ok := errors.AsType[*errs.Error](err)
			if !ok || e.Kind != tt.wantKind {
				t.Fatalf("DiscoverIssuer = %v, want an error of kind %s", err, tt.wantKind)
			}
			for k, v := range tt.detail {
				if e.Detail[k] != v {
					t.Errorf("detail %s = %q, want %q (all: %v)", k, e.Detail[k], v, e.Detail)
				}
			}
			if len(e.Detail) != len(tt.detail) {
				t.Errorf("detail = %v, want only %v", e.Detail, tt.detail)
			}
			if strings.Contains(err.Error(), "127.0.0.1") || strings.Contains(e.Message(), "127.0.0.1") {
				t.Errorf("the error names the issuer's address: %v", err)
			}
		})
	}
}

func TestDiscoverIssuerWithoutAnIssuerIsAConfigurationError(t *testing.T) {
	t.Parallel()
	err := New(t.Context(), Options{Logger: discardLogger(), Clock: newManualClock(), IDs: ids.UUIDv7{}}).DiscoverIssuer(oidcCtx(t))
	if e, ok := errors.AsType[*errs.Error](err); !ok || e.Kind != errs.Invalid || e.Detail["variable"] != "COHIVELA_OIDC_ISSUER" || e.Detail["rule"] != "required" {
		t.Errorf("DiscoverIssuer = %v, want invalid: COHIVELA_OIDC_ISSUER required", err)
	}
}

func TestDiscoveryAtStartMakesIDTokensVerifiable(t *testing.T) {
	t.Parallel()
	iss := httpapitest.NewIssuer(t)
	x := New(t.Context(), Options{
		Logger: discardLogger(), Clock: newManualClock(), IDs: ids.UUIDv7{},
		OIDCIssuer: iss.URL(), OIDCClientID: iss.ClientID, OIDCTransport: iss.Transport(),
	})
	if err := x.DiscoverIssuer(oidcCtx(t)); err != nil {
		t.Fatal(err)
	}
	// Verification then needs no discovery request of its own.
	if err := x.a.verifier.Available(oidcCtx(t)); err != nil {
		t.Errorf("Available after DiscoverIssuer = %v, want nil", err)
	}
	if iss.DiscoveryHits() != 1 {
		t.Errorf("discovery hits = %d, want 1", iss.DiscoveryHits())
	}
}
