//go:build integration

package grpctranscode_test

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/fp8/lite-auth-proxy/internal/auth/jwt"
	"github.com/fp8/lite-auth-proxy/internal/config"
	_ "github.com/fp8/lite-auth-proxy/internal/plugins/apikey"
	"github.com/fp8/lite-auth-proxy/internal/proxy"
)

// The gRPC path answers requests itself, so it must enforce the same
// authentication as the HTTP path, not only JWT.
func TestGRPCTranscodeEnforcesAPIKey(t *testing.T) {
	addr, stop := startTestGRPCServer(t, false, false)
	defer stop()

	cfg := &config.Config{
		Server: config.ServerConfig{
			TargetURL:    "http://" + addr,
			IncludePaths: []string{"/*"},
			ExcludePaths: []string{"/test.v1.Greeter/SayHello"},
			HealthCheck:  config.HealthCheck{Path: "/healthz"},
		},
		GRPC: config.GRPCConfig{Enabled: true, RouteMode: "convention", RequestTimeoutSecs: 5, ForwardAuthHeaders: true},
		Auth: config.AuthConfig{
			HeaderPrefix: "X-AUTH-",
			APIKey: config.APIKeyConfig{
				Enabled: true,
				Name:    "X-API-KEY",
				Value:   "s3cret",
				Payload: map[string]string{"user-id": "robot"},
			},
		},
	}
	handler, err := proxy.NewHandler(cfg, slog.Default())
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	server := httptest.NewServer(handler)
	defer server.Close()
	waitReady(t, server.URL)

	call := func(method, key string) (int, string) {
		req, _ := http.NewRequest("POST", server.URL+"/test.v1.Greeter/"+method, strings.NewReader(`{"message":"hi","name":"x"}`))
		if key != "" {
			req.Header.Set("X-API-KEY", key)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(body)
	}

	if code, body := call("Echo", ""); code != http.StatusUnauthorized {
		t.Errorf("no key: got %d %s, want 401", code, body)
	}
	if code, body := call("Echo", "wrong"); code != http.StatusUnauthorized {
		t.Errorf("wrong key: got %d %s, want 401", code, body)
	}
	if code, body := call("Echo", "s3cret"); code != http.StatusOK || !strings.Contains(body, "robot") {
		t.Errorf("right key: got %d %s, want 200 with the forwarded identity", code, body)
	}
	if code, body := call("SayHello", ""); code != http.StatusOK {
		t.Errorf("excluded path: got %d %s, want 200", code, body)
	}
}

func TestGRPCTranscodeEnforcesAllowedEmails(t *testing.T) {
	addr, stop := startTestGRPCServer(t, false, false)
	defer stop()

	key, err := jwt.GenerateRSAKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/jwks" {
			_ = json.NewEncoder(w).Encode(map[string]any{"keys": []jwt.JWK{{
				KTy: "RSA", Kid: "k", Use: "sig", Alg: "RS256",
				N: base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
				E: base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
			}}})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"jwks_uri": "http://" + r.Host + "/jwks"})
	}))
	defer issuer.Close()

	cfg := &config.Config{
		Server: config.ServerConfig{
			TargetURL:    "http://" + addr,
			IncludePaths: []string{"/*"},
			HealthCheck:  config.HealthCheck{Path: "/healthz"},
		},
		GRPC: config.GRPCConfig{Enabled: true, RouteMode: "convention", RequestTimeoutSecs: 5, ForwardAuthHeaders: true},
		Auth: config.AuthConfig{
			HeaderPrefix: "X-AUTH-",
			JWT: config.JWTConfig{
				Enabled:       true,
				Issuer:        issuer.URL,
				Audience:      "aud",
				ToleranceSecs: 30,
				CacheTTLMins:  60,
				Mappings:      map[string]string{"sub": "USER-ID"},
				AllowedEmails: []string{"alice@example.com"},
			},
		},
	}
	handler, err := proxy.NewHandler(cfg, slog.Default())
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	server := httptest.NewServer(handler)
	defer server.Close()
	waitReady(t, server.URL)

	for name, want := range map[string]int{"alice": http.StatusOK, "bob": http.StatusUnauthorized, "": http.StatusUnauthorized} {
		req, _ := http.NewRequest("POST", server.URL+"/test.v1.Greeter/Echo", strings.NewReader(`{}`))
		if name != "" {
			b := jwt.NewTokenBuilder("RS256", key, "k")
			b.WithIssuer(issuer.URL).WithAudience("aud").WithIssuedAt(time.Now()).WithExpiresAt(time.Now().Add(time.Hour))
			b.WithClaim("sub", name)
			b.WithClaim("email", name+"@example.com")
			token, err := b.Build()
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("%q: got %d %s, want %d", name, resp.StatusCode, body, want)
		}
		if want == http.StatusOK && !strings.Contains(string(body), name) {
			t.Errorf("%q: identity was not forwarded: %s", name, body)
		}
	}
}
