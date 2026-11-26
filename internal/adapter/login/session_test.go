package login

import (
	"encoding/base64"
	"encoding/json"
	"slices"
	"testing"
	"time"
)

// compactToken is an ID token as the login file may hold it: three segments
// whose payload is claims. Its signature is not one: readStored never checks it.
func compactToken(t testing.TB, claims map[string]any) string {
	t.Helper()
	payload, err := json.Marshal(claims)
	if err != nil {
		t.Fatalf("marshal the claims: %v", err)
	}
	enc := base64.RawURLEncoding.EncodeToString
	return enc([]byte(`{"alg":"RS256"}`)) + "." + enc(payload) + "." + enc([]byte("signature"))
}

func TestDecideRenewsAtMostSixtySecondsBeforeExp(t *testing.T) {
	t.Parallel()
	exp := epoch.Add(time.Hour)
	tests := []struct {
		name        string
		ahead       time.Duration // exp minus now
		refreshable bool
		want        action
	}{
		{"an hour ahead", time.Hour, true, actionUse},
		{"one microsecond more than the skew ahead", renewSkew + time.Microsecond, true, actionUse},
		{"exactly the skew ahead", renewSkew, true, actionRenew},
		{"one microsecond less than the skew ahead", renewSkew - time.Microsecond, true, actionRenew},
		{"one microsecond ahead", time.Microsecond, true, actionRenew},
		{"exactly at exp", 0, true, actionRenew},
		{"after exp", -time.Second, true, actionRenew},
		{"an hour ahead without a refresh token", time.Hour, false, actionUse},
		{"one microsecond more than the skew ahead without a refresh token", renewSkew + time.Microsecond, false, actionUse},
		{"exactly the skew ahead without a refresh token", renewSkew, false, actionUse},
		{"one microsecond ahead without a refresh token", time.Microsecond, false, actionUse},
		{"exactly at exp without a refresh token", 0, false, actionEnd},
		{"after exp without a refresh token", -time.Second, false, actionEnd},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := decide(exp, tt.refreshable, exp.Add(-tt.ahead)); got != tt.want {
				t.Errorf("decide = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestSameSetIgnoresOrderAndRepetition(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		a, b []string
		want bool
	}{
		{"one value", []string{"a"}, []string{"a"}, true},
		{"the same values in another order", []string{"a", "b"}, []string{"b", "a"}, true},
		{"a repeated value", []string{"a", "a"}, []string{"a"}, true},
		{"another value", []string{"a"}, []string{"b"}, false},
		{"one value added", []string{"a"}, []string{"a", "b"}, false},
		{"one value removed", []string{"a", "b"}, []string{"a"}, false},
		{"a value that differs by case", []string{"a"}, []string{"A"}, false},
		{"a value that differs by a trailing slash", []string{"https://a"}, []string{"https://a/"}, false},
		{"nothing against nothing", nil, nil, true},
		{"nothing against a value", nil, []string{"a"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			a, b := slices.Clone(tt.a), slices.Clone(tt.b)
			if got := sameSet(tt.a, tt.b); got != tt.want {
				t.Errorf("sameSet(%v, %v) = %v, want %v", tt.a, tt.b, got, tt.want)
			}
			if !slices.Equal(a, tt.a) || !slices.Equal(b, tt.b) {
				t.Error("sameSet changed its arguments")
			}
		})
	}
}

func TestReadStoredReadsTheClaimsByTheirExactNames(t *testing.T) {
	t.Parallel()
	base := func() map[string]any {
		return map[string]any{"iss": "https://i.example", "sub": "s", "aud": "c", "exp": 1000, "iat": 900}
	}
	with := func(k string, v any) map[string]any {
		m := base()
		if v == nil {
			delete(m, k)
		} else {
			m[k] = v
		}
		return m
	}
	t.Run("a verified token's claims are read", func(t *testing.T) {
		t.Parallel()
		claims := base()
		claims["azp"], claims["auth_time"], claims["nonce"] = "c", 800, "n"
		claims["aud"] = []string{"c", "d"}
		got, ok := readStored(compactToken(t, claims))
		if !ok {
			t.Fatal("readStored refused a token with every claim")
		}
		want := storedToken{
			iss: "https://i.example", sub: "s", azp: "c", aud: []string{"c", "d"},
			exp: time.Unix(1000, 0).UTC(), authTime: time.Unix(800, 0).UTC(), hasAuthTime: true, nonce: "n", hasNonce: true,
		}
		if got.iss != want.iss || got.sub != want.sub || got.azp != want.azp || !slices.Equal(got.aud, want.aud) ||
			!got.exp.Equal(want.exp) || !got.authTime.Equal(want.authTime) || !got.hasAuthTime || got.nonce != want.nonce || !got.hasNonce {
			t.Errorf("readStored = %+v, want %+v", got, want)
		}
	})
	t.Run("a token with only the required claims has no auth_time, azp or nonce", func(t *testing.T) {
		t.Parallel()
		got, ok := readStored(compactToken(t, base()))
		if !ok || got.hasAuthTime || got.hasNonce || got.azp != "" || !slices.Equal(got.aud, []string{"c"}) {
			t.Errorf("readStored = %+v, %v", got, ok)
		}
	})
	t.Run("an auth_time of zero is a claim that is there", func(t *testing.T) {
		t.Parallel()
		got, ok := readStored(compactToken(t, with("auth_time", 0)))
		if !ok || !got.hasAuthTime {
			t.Errorf("readStored = %+v, %v, want the auth_time of 1970", got, ok)
		}
	})
	refused := []struct {
		name string
		raw  func(t testing.TB) string
	}{
		{"no dot", func(testing.TB) string { return "abc" }},
		{"two segments", func(testing.TB) string { return "a.b" }},
		{"four segments", func(testing.TB) string { return "a.b.c.d" }},
		{"a payload that is not base64url", func(testing.TB) string { return "a.%%%.c" }},
		{"a payload that is not JSON", func(testing.TB) string { return "a." + base64.RawURLEncoding.EncodeToString([]byte("nope")) + ".c" }},
		{"a payload that is null", func(testing.TB) string { return "a." + base64.RawURLEncoding.EncodeToString([]byte("null")) + ".c" }},
		{"a payload that is an array", func(testing.TB) string { return "a." + base64.RawURLEncoding.EncodeToString([]byte("[]")) + ".c" }},
		{"no iss", func(t testing.TB) string { return compactToken(t, with("iss", nil)) }},
		{"an iss that is a number", func(t testing.TB) string { return compactToken(t, with("iss", 5)) }},
		{"no sub", func(t testing.TB) string { return compactToken(t, with("sub", nil)) }},
		{"a sub that is null", func(t testing.TB) string {
			return compactToken(t, map[string]any{"iss": "i", "sub": nil, "aud": "c", "exp": 1})
		}},
		{"a sub under another letter case", func(t testing.TB) string {
			m := with("sub", nil)
			m["Sub"] = "s"
			return compactToken(t, m)
		}},
		{"no exp", func(t testing.TB) string { return compactToken(t, with("exp", nil)) }},
		{"an exp that is a string", func(t testing.TB) string { return compactToken(t, with("exp", "1000")) }},
		{"an exp that is negative", func(t testing.TB) string { return compactToken(t, with("exp", -1)) }},
		{"no aud", func(t testing.TB) string { return compactToken(t, with("aud", nil)) }},
		{"an aud that is a number", func(t testing.TB) string { return compactToken(t, with("aud", 7)) }},
		{"an aud list that holds a number", func(t testing.TB) string { return compactToken(t, with("aud", []any{"c", 7})) }},
		{"an azp that is a number", func(t testing.TB) string { return compactToken(t, with("azp", 7)) }},
		{"an azp that is null", func(t testing.TB) string { return compactToken(t, with("azp", json.RawMessage("null"))) }},
		{"an auth_time that is a string", func(t testing.TB) string { return compactToken(t, with("auth_time", "800")) }},
		{"a nonce that is a number", func(t testing.TB) string { return compactToken(t, with("nonce", 7)) }},
	}
	for _, tt := range refused {
		t.Run(tt.name+" is refused", func(t *testing.T) {
			t.Parallel()
			if got, ok := readStored(tt.raw(t)); ok {
				t.Errorf("readStored accepted it as %+v", got)
			}
		})
	}
}

// TestRenewableAppliesTheRulesOfSection96 is the table of 09 §9.6, Renewal:
// iss, sub and azp equal, aud the same set, a nonce that is present equal, and
// an auth_time that is neither new nor later.
func TestRenewableAppliesTheRulesOfSection96(t *testing.T) {
	t.Parallel()
	at := time.Unix(1_000, 0).UTC()
	stored := storedToken{
		iss: "https://i.example", sub: "s", azp: "c", aud: []string{"c", "d"},
		authTime: at, hasAuthTime: true, nonce: "n", hasNonce: true,
	}
	same := func() verifiedToken {
		return verifiedToken{iss: "https://i.example", sub: "s", azp: "c", aud: []string{"c", "d"}, authTime: at, nonce: "n", hasNonce: true}
	}
	tests := []struct {
		name   string
		stored func(s *storedToken)
		got    func(g *verifiedToken)
		want   bool
	}{
		{"every claim the same", nil, nil, true},
		{"another iss", nil, func(g *verifiedToken) { g.iss = "https://other.example" }, false},
		{"an iss that differs by a trailing slash", nil, func(g *verifiedToken) { g.iss += "/" }, false},
		{"another sub", nil, func(g *verifiedToken) { g.sub = "other" }, false},
		{"a sub that differs by case", nil, func(g *verifiedToken) { g.sub = "S" }, false},
		{"another azp", nil, func(g *verifiedToken) { g.azp = "other" }, false},
		{"an azp the stored token lacks", func(s *storedToken) { s.azp = "" }, nil, false},
		{"no azp where the stored token has one", nil, func(g *verifiedToken) { g.azp = "" }, false},
		{"the same audiences in another order", nil, func(g *verifiedToken) { g.aud = []string{"d", "c"} }, true},
		{"an audience repeated", nil, func(g *verifiedToken) { g.aud = []string{"c", "d", "d"} }, true},
		{"an audience removed", nil, func(g *verifiedToken) { g.aud = []string{"c"} }, false},
		{"an audience added", nil, func(g *verifiedToken) { g.aud = []string{"c", "d", "e"} }, false},
		{"another audience", nil, func(g *verifiedToken) { g.aud = []string{"c", "e"} }, false},
		{"a single audience against a list of that one value", func(s *storedToken) { s.aud = []string{"c"} }, func(g *verifiedToken) { g.aud, g.azp = []string{"c", "c"}, "c" }, true},
		{"no nonce where the stored token has one", nil, func(g *verifiedToken) { g.nonce, g.hasNonce = "", false }, true},
		{"another nonce", nil, func(g *verifiedToken) { g.nonce = "other" }, false},
		{"an empty nonce against a stored one", nil, func(g *verifiedToken) { g.nonce = "" }, false},
		{"a nonce the stored token lacks", func(s *storedToken) { s.nonce, s.hasNonce = "", false }, nil, false},
		{"an empty nonce against a stored token with none", func(s *storedToken) { s.nonce, s.hasNonce = "", false }, func(g *verifiedToken) { g.nonce = "" }, false},
		{"the same auth_time", nil, nil, true},
		{"an auth_time one second earlier", nil, func(g *verifiedToken) { g.authTime = at.Add(-time.Second) }, true},
		{"an auth_time one second later", nil, func(g *verifiedToken) { g.authTime = at.Add(time.Second) }, false},
		{"no auth_time where the stored token has one", nil, func(g *verifiedToken) { g.authTime = time.Time{} }, true},
		{"an auth_time the stored token lacks", func(s *storedToken) { s.authTime, s.hasAuthTime = time.Time{}, false }, nil, false},
		{"no auth_time on either side", func(s *storedToken) { s.authTime, s.hasAuthTime = time.Time{}, false }, func(g *verifiedToken) { g.authTime = time.Time{} }, true},
		{"an auth_time of 1970 against a stored one of 1970", func(s *storedToken) { s.authTime = time.Unix(0, 0).UTC() }, func(g *verifiedToken) { g.authTime = time.Unix(0, 0).UTC() }, true},
		{"an auth_time of 1970 against a stored token with none", func(s *storedToken) { s.authTime, s.hasAuthTime = time.Time{}, false }, func(g *verifiedToken) { g.authTime = time.Unix(0, 0).UTC() }, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s, g := stored, same()
			s.aud = slices.Clone(stored.aud)
			if tt.stored != nil {
				tt.stored(&s)
			}
			if tt.got != nil {
				tt.got(&g)
			}
			if got := renewable(s, g); got != tt.want {
				t.Errorf("renewable = %v, want %v", got, tt.want)
			}
		})
	}
}
