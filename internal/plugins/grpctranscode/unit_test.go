package grpctranscode

import (
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/fp8/lite-auth-proxy/internal/config"
	"github.com/fp8/lite-auth-proxy/internal/plugin"
	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"
)

func TestDialBackendWithTLS(t *testing.T) {
	bc, err := dialBackend(t.Context(), config.GRPCBackend{Address: "localhost:443"}, true)
	if err != nil {
		t.Fatalf("a TLS backend must be dialable: %v", err)
	}
	_ = bc.close()
}

func TestRouteMatchPrefersTheMostSpecificTemplate(t *testing.T) {
	bc := &backendConn{address: "a"}
	var entries []routeEntry
	for _, tpl := range []string{"/v1/{path=**}", "/v1/{id}", "/v1/{id}:cancel", "/v1/list", "/v1.0/x", "/v2/{name=shelves/*}"} {
		e, err := buildAnnotationRoute("", "GET", tpl, "", tpl, nil, nil, bc)
		if err != nil {
			t.Fatal(err)
		}
		entries = append(entries, e)
	}
	rt := newRouteTable()
	rt.setBackendRoutes(bc, entries)

	for path, want := range map[string]string{
		"/v1/list":      "/v1/list",
		"/v1/42":        "/v1/{id}",
		"/v1/42:cancel": "/v1/{id}:cancel",
		"/v1/a/b":       "/v1/{path=**}",
		"/v1.0/x":       "/v1.0/x",
		"/v1a0/x":       "", // a dot in a template is a literal dot
		"/v2/shelves/7": "/v2/{name=shelves/*}",
		"/v2/other/7":   "",
	} {
		e, _ := rt.match("GET", path)
		got := ""
		if e != nil {
			got = e.pathTpl
		}
		if got != want {
			t.Errorf("%s: matched %q, want %q", path, got, want)
		}
	}
}

func TestSetStringField(t *testing.T) {
	// FieldDescriptorProto/DescriptorProto/FileDescriptorProto have the kinds needed.
	file := dynamicpb.NewMessage((&descriptorpb.FileDescriptorProto{}).ProtoReflect().Descriptor())
	fields := file.Descriptor().Fields()
	set := func(name string, vals ...string) error {
		return setStringField(file, fields.ByName(protoreflect.Name(name)), vals...)
	}
	if err := set("dependency", "a.proto", "b.proto"); err != nil {
		t.Fatal(err)
	}
	if n := file.Get(fields.ByName("dependency")).List().Len(); n != 2 {
		t.Errorf("repeated field has %d values, want 2", n)
	}
	if err := set("message_type", "x"); err != nil {
		t.Errorf("a repeated message is ignored, got %v", err)
	}
	if err := set("public_dependency", "x"); err == nil {
		t.Error("a non-numeric value for an integer field must be an error")
	}
}

// A backend that failed one health check must come back when requests arrive,
// even if nothing polls /healthz.
func TestRequestPathRecoversAfterFailedHealthCheck(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	backend := health.NewServer()
	srv := grpc.NewServer()
	healthpb.RegisterHealthServer(srv, backend)
	go func() { _ = srv.Serve(lis) }()
	defer srv.Stop()

	cfg := &config.Config{
		Server: config.ServerConfig{TargetURL: "http://" + lis.Addr().String()},
		GRPC:   config.GRPCConfig{Enabled: true, RouteMode: "convention"},
	}
	p := &grpcTranscodePlugin{}
	mws, err := p.BuildMiddleware(&plugin.Deps{
		Config:       cfg,
		Logger:       slog.Default(),
		Authenticate: func(*http.Request) *plugin.AuthFailure { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Stop() }()

	bc := p.backends[0]
	check := healthpb.File_grpc_health_v1_health_proto.Services().ByName("Health").Methods().ByName("Check")
	p.router.setBackendRoutes(bc, []routeEntry{
		buildConventionRoute("", "grpc.health.v1.Health/Check", check.Input(), check.Output(), bc),
	})
	bc.discovered = true

	backend.SetServingStatus("", healthpb.HealthCheckResponse_NOT_SERVING)
	if p.Ready() == nil {
		t.Fatal("expected not ready")
	}
	backend.SetServingStatus("", healthpb.HealthCheckResponse_SERVING)
	bc.lastProbeAt = time.Now().Add(-2 * discoveryProbeThrottle)

	rec := httptest.NewRecorder()
	mws[0](nil).ServeHTTP(rec, httptest.NewRequest("POST", "/grpc.health.v1.Health/Check", strings.NewReader("{}")))
	if rec.Code != http.StatusOK {
		t.Errorf("got %d %s, want 200", rec.Code, rec.Body)
	}
}
