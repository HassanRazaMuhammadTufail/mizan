package staffapi

import (
	"context"
	"log/slog"
	"regexp"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls"
)

// Metadata keys.
const (
	AuthorizationHeader = "authorization"
	ActorHeader         = "x-mizan-actor"
	CorrelationHeader   = "x-correlation-id"
)

var correlationPattern = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)

// Principal is the verified person making a call.
type Principal struct {
	Subject  string   // Keycloak user id
	Roles    []string // every realm role in the token
	Granting []string // the roles that allowed this RPC
	ClientID string   // azp
}

// Actor is the x-mizan-actor value the backends get.
func (p Principal) Actor() string { return "user:" + p.Subject }

type principalKey struct{}
type correlationKey struct{}
type noteKey struct{}

// note lets a handler record why it refused a call, for the audit line.
type note struct{ refusal string }

func noteRefusal(ctx context.Context, reason string) {
	if n, ok := ctx.Value(noteKey{}).(*note); ok {
		n.refusal = reason
	}
}

// PrincipalFrom returns the verified person; ok is false outside an
// authorised call.
func PrincipalFrom(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(principalKey{}).(Principal)
	return p, ok
}

func correlationFrom(ctx context.Context) string {
	s, _ := ctx.Value(correlationKey{}).(string)
	return s
}

// CallerFunc returns the calling service's name from its verified client
// certificate, or an error.
type CallerFunc func(ctx context.Context) (string, error)

// CertCaller reads the caller's service name from the verified mTLS client
// certificate.
func CertCaller(ctx context.Context) (string, error) {
	p, ok := peer.FromContext(ctx)
	if !ok {
		return "", status.Error(codes.Unauthenticated, "unauthenticated")
	}
	info, ok := p.AuthInfo.(credentials.TLSInfo)
	if !ok {
		return "", status.Error(codes.Unauthenticated, "unauthenticated")
	}
	return mtls.PeerName(info.State)
}

// Guard is the staff API's front door: which services may call it at all,
// how the person's token is checked, and which roles may call what.
type Guard struct {
	// Callers are the service names (client certificate CN) allowed to call
	// the staff API: Kong's staff-plane identity. Empty refuses everyone.
	Callers  []string
	Caller   CallerFunc
	Verifier *Verifier
	Policy   RolePolicy
	Logger   *slog.Logger
}

var (
	errUnauthenticated = status.Error(codes.Unauthenticated, "unauthenticated")
	errForbidden       = status.Error(codes.PermissionDenied, "permission denied")
)

// Unary authenticates the caller service and the person, authorises the RPC
// by role, runs it and writes one audit line, whatever the outcome.
func (g *Guard) Unary() grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (resp any, err error) {
		start := time.Now()
		var (
			pr      Principal
			refusal string
			n       = &note{}
		)
		md, _ := metadata.FromIncomingContext(ctx)
		cid := ""
		if v := md.Get(CorrelationHeader); len(v) == 1 && correlationPattern.MatchString(v[0]) {
			cid = v[0]
		}
		defer func() {
			if r := recover(); r != nil {
				g.Logger.ErrorContext(ctx, "panic in handler", "rpc", info.FullMethod, "stack", string(debug.Stack()))
				err = status.Error(codes.Internal, "internal error")
				resp = nil
			}
			if refusal == "" {
				refusal = n.refusal
			}
			g.audit(ctx, info.FullMethod, req, pr, cid, refusal, err, time.Since(start))
		}()

		pr, refusal, err = g.authorize(ctx, md, info.FullMethod)
		if err != nil {
			return nil, err
		}
		ctx = context.WithValue(ctx, principalKey{}, pr)
		ctx = context.WithValue(ctx, correlationKey{}, cid)
		ctx = context.WithValue(ctx, noteKey{}, n)
		return handler(ctx, req)
	}
}

// Stream refuses every streaming call: the staff API has none.
func (g *Guard) Stream() grpc.StreamServerInterceptor {
	return func(_ any, ss grpc.ServerStream, info *grpc.StreamServerInfo, _ grpc.StreamHandler) error {
		g.audit(ss.Context(), info.FullMethod, nil, Principal{}, "", "streaming not allowed", errForbidden, 0)
		return errForbidden
	}
}

// authorize returns the principal, or a refusal reason (for the audit line)
// and the generic error the caller sees.
func (g *Guard) authorize(ctx context.Context, md metadata.MD, method string) (Principal, string, error) {
	row, ok := g.Policy[method]
	if !ok || len(row) == 0 {
		return Principal{}, "rpc not in policy", errForbidden
	}
	if g.Caller == nil {
		return Principal{}, "no caller check configured", errUnauthenticated
	}
	svc, err := g.Caller(ctx)
	if err != nil {
		return Principal{}, "caller certificate", errUnauthenticated
	}
	if !slices.Contains(g.Callers, svc) {
		return Principal{}, "caller service " + svc + " not allowed", errForbidden
	}

	auth := md.Get(AuthorizationHeader)
	if len(auth) != 1 {
		return Principal{}, "authorization header missing or repeated", errUnauthenticated
	}
	scheme, raw, ok := strings.Cut(auth[0], " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return Principal{}, "authorization scheme", errUnauthenticated
	}
	claims, err := g.Verifier.Verify(strings.TrimSpace(raw))
	if err != nil {
		return Principal{}, "token: " + RefusalReason(err), errUnauthenticated
	}
	pr := Principal{Subject: claims.Subject, Roles: claims.Roles, ClientID: claims.ClientID}

	// Kong sets x-mizan-actor from the token it checked. If one arrives it
	// must say the same as the token; a different one is a spoof (or a Kong
	// bug) and the call is refused rather than silently corrected.
	if a := md.Get(ActorHeader); len(a) > 0 {
		if len(a) != 1 || a[0] != pr.Actor() {
			return Principal{}, "x-mizan-actor does not match the token", errUnauthenticated
		}
	}

	pr.Granting = g.Policy.Granting(method, claims.Roles)
	if len(pr.Granting) == 0 {
		return pr, "no role allows this rpc", errForbidden
	}
	return pr, "", nil
}

// targeted is implemented by request messages that name what they act on.
// Only ids are logged: never names, contact details or free text.
type (
	customerTarget interface{ GetCustomerId() string }
	caseTarget     interface{ GetCaseId() string }
	changeTarget   interface{ GetChangeId() string }
	paymentTarget  interface{ GetPaymentId() string }
	accountTarget  interface{ GetAccountId() string }
	alertTarget    interface{ GetAlertId() string }
	strTarget      interface{ GetStrId() string }
)

func targets(req any) []any {
	var out []any
	add := func(k, v string) {
		if v != "" {
			out = append(out, slog.String(k, truncate(v)))
		}
	}
	if r, ok := req.(customerTarget); ok {
		add("customer_id", r.GetCustomerId())
	}
	if r, ok := req.(caseTarget); ok {
		add("case_id", r.GetCaseId())
	}
	if r, ok := req.(changeTarget); ok {
		add("change_id", r.GetChangeId())
	}
	if r, ok := req.(paymentTarget); ok {
		add("payment_id", r.GetPaymentId())
	}
	if r, ok := req.(accountTarget); ok {
		add("account_id", r.GetAccountId())
	}
	if r, ok := req.(alertTarget); ok {
		add("alert_id", r.GetAlertId())
	}
	if r, ok := req.(strTarget); ok {
		add("str_id", r.GetStrId())
	}
	return out
}

// truncate bounds what an unauthenticated caller can write into the log.
func truncate(s string) string {
	if len(s) > 64 {
		return s[:64] + "..."
	}
	return s
}

// audit writes the one structured line every call gets: who (actor and the
// roles that allowed it), what (the RPC and the ids it targets), how it
// ended. Nothing personal: ids only, never request bodies or the token.
func (g *Guard) audit(ctx context.Context, method string, req any, pr Principal, cid, refusal string, err error, d time.Duration) {
	attrs := []any{
		slog.String("rpc", method),
		slog.String("code", status.Code(err).String()),
		slog.Int64("duration_ms", d.Milliseconds()),
	}
	if pr.Subject != "" {
		attrs = append(attrs, slog.String("actor", pr.Actor()), slog.Any("roles", pr.Roles))
		if len(pr.Granting) > 0 {
			attrs = append(attrs, slog.Any("granted_by", pr.Granting))
		}
		if pr.ClientID != "" {
			attrs = append(attrs, slog.String("client_id", pr.ClientID))
		}
	}
	if cid != "" {
		attrs = append(attrs, slog.String("correlation_id", cid))
	}
	if refusal != "" {
		attrs = append(attrs, slog.String("refusal", refusal))
	}
	if t := targets(req); len(t) > 0 {
		attrs = append(attrs, slog.Group("target", t...))
	}
	level := slog.LevelInfo
	if refusal != "" {
		level = slog.LevelWarn
	}
	g.Logger.Log(ctx, level, "staff call", attrs...)
}
