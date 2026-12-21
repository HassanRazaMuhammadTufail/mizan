// Command echo is a test upstream for `make edge-check` (docs/runbooks/edge.md).
// It is not a service and never runs in the stack: the check starts it on the
// compose network under the names of the real backends (customers, payments),
// so Kong reaches it through its real configuration.
//
// It serves gRPC over mutual TLS exactly as the backends do (the
// internal/platform/mtls server configuration: TLS 1.3, a client certificate
// from the local CA required), presenting the certificate named by the SNI
// the client asks for. Every method is answered with an empty message, and
// the response headers say what arrived:
//
//	echo-method          the full gRPC method
//	echo-client-cn       the CN of the verified client certificate (the service Kong presented)
//	echo-sni             the server name Kong asked for
//	echo-h-<name>        each request header Kong forwarded, one value per header value;
//	                     credentials (authorization, apikey) are reported as "present"
//
// Configuration (environment): ECHO_ADDR (default :9090), ECHO_CERT_DIR
// (default /certs, holding ca.crt and <name>.crt/.key), ECHO_NAMES (default
// "customers,payments"), ECHO_ANY_SNI ("1": answer every server name with
// the first name's certificate, to play an impostor) and ECHO_REFUSE
// (comma-separated "<full method>=<REASON>": those methods are refused with
// PERMISSION_DENIED and a google.rpc.ErrorInfo carrying REASON, as a backend
// refuses, so the check can follow the reason to the client). Each TLS
// ClientHello is logged ("client hello"), so a refused handshake still shows
// the caller came. Every call is logged ("echo") with the caller's
// certificate name and identity headers, so the check can see what a
// service behind Kong (the staff API) sent on.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(log); err != nil {
		log.Error("echo stopped", "error", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	addr := env("ECHO_ADDR", ":9090")
	dir := env("ECHO_CERT_DIR", "/certs")
	names := strings.Split(env("ECHO_NAMES", "customers,payments"), ",")

	cfg, err := serverConfig(log, dir, names, os.Getenv("ECHO_ANY_SNI") == "1")
	if err != nil {
		return err
	}
	refuse := map[string]string{}
	for _, r := range strings.Split(os.Getenv("ECHO_REFUSE"), ",") {
		if m, reason, ok := strings.Cut(strings.TrimSpace(r), "="); ok {
			refuse[m] = reason
		}
	}
	srv := grpc.NewServer(
		grpc.Creds(credentials.NewTLS(cfg)),
		grpc.UnknownServiceHandler(func(_ any, stream grpc.ServerStream) error {
			return echo(log, stream, refuse)
		}),
	)
	lis, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", addr)
	if err != nil {
		return err
	}
	log.Info("echo listening", "addr", addr, "names", names)
	return srv.Serve(lis)
}

// serverConfig is mtls.ServerConfig for each name, joined into one
// configuration that picks the certificate by SNI.
func serverConfig(log *slog.Logger, dir string, names []string, anySNI bool) (*tls.Config, error) {
	byName := map[string]*tls.Config{}
	for _, n := range names {
		c, err := mtls.ServerConfig(mtls.Files{
			Cert: filepath.Join(dir, n+".crt"),
			Key:  filepath.Join(dir, n+".key"),
			CA:   filepath.Join(dir, "ca.crt"),
		})
		if err != nil {
			return nil, err
		}
		byName[n] = c
	}
	if len(byName) == 0 {
		return nil, errors.New("echo: no names")
	}
	first := byName[names[0]]
	return &tls.Config{
		MinVersion: tls.VersionTLS13,
		ClientAuth: tls.RequireAndVerifyClientCert,
		ClientCAs:  first.ClientCAs,
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			log.Info("client hello", "sni", hello.ServerName)
			c, ok := byName[hello.ServerName]
			if !ok && anySNI {
				return first, nil
			}
			if !ok {
				return nil, fmt.Errorf("echo: no certificate for %q", hello.ServerName)
			}
			return c, nil
		},
	}, nil
}

func echo(log *slog.Logger, stream grpc.ServerStream, refuse map[string]string) error {
	ctx := stream.Context()
	method, _ := grpc.MethodFromServerStream(stream)

	// Drain the request; its bytes decode into Empty as unknown fields.
	if err := stream.RecvMsg(&emptypb.Empty{}); err != nil {
		return err
	}

	cn, sni := "none", ""
	if p, ok := peer.FromContext(ctx); ok {
		if info, ok := p.AuthInfo.(credentials.TLSInfo); ok {
			sni = info.State.ServerName
			if n, err := mtls.PeerName(info.State); err == nil {
				cn = n
			}
		}
	}
	out := metadata.Pairs("echo-method", method, "echo-client-cn", cn, "echo-sni", sni)
	in, _ := metadata.FromIncomingContext(ctx)
	keys := make([]string, 0, len(in))
	for k := range in {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if strings.HasSuffix(k, "-bin") || strings.HasPrefix(k, ":") {
			continue
		}
		for _, v := range in[k] {
			if k == "authorization" || k == "apikey" {
				v = "present"
			}
			out.Append("echo-h-"+k, v)
		}
	}
	if err := stream.SendHeader(out); err != nil {
		return err
	}
	log.Info("echo", "method", method, "client_cn", cn, "sni", sni,
		"actor", in.Get("x-mizan-actor"), "client_id", in.Get("x-mizan-client-id"),
		"correlation_id", in.Get("x-correlation-id"))
	if reason, ok := refuse[method]; ok {
		st, err := status.New(codes.PermissionDenied, "echo refuses "+method).
			WithDetails(&errdetails.ErrorInfo{Domain: "echo.mizan", Reason: reason})
		if err != nil {
			return err
		}
		return st.Err()
	}
	return stream.SendMsg(&emptypb.Empty{})
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
