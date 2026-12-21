// Package service is the AML service's gRPC API (proto/mizan/aml/v1): the
// analyst's view of the alert queue. Only the console may call it
// (AmlPolicy), and only for a member of staff (user: actors). Alerts are
// raised by the rules engine (internal/aml/engine); here staff list, read,
// assign, close and escalate them, each in one audited transaction
// (internal/aml/store), and draft, decide and export suspicious
// transaction reports from escalated alerts (strs.go).
package service

import (
	"context"
	"encoding/base64"
	"errors"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/types/known/timestamppb"

	amlv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/aml/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/goaml"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
)

// Page sizes.
const (
	DefaultPageSize = 50
	MaxPageSize     = 200
)

var (
	alertIDPattern = regexp.MustCompile(`^[a-z_]{1,40}:[A-Za-z0-9_.:-]{1,300}$`)
	idPattern      = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,128}$`)
	rulePattern    = regexp.MustCompile(`^[a-z_]{1,40}$`)
)

// Service implements amlv1.AmlServiceServer.
type Service struct {
	amlv1.UnimplementedAmlServiceServer
	st     *store.Store
	id     IdentityFromContext
	log    *slog.Logger
	entity goaml.Entity
}

// Option configures New.
type Option func(*Service)

// WithReportingEntity sets the reporting entity written into exported
// reports (the FIU-assigned rentity_id). Without one, ExportStr refuses
// with REPORTING_NOT_CONFIGURED.
func WithReportingEntity(e goaml.Entity) Option { return func(s *Service) { s.entity = e } }

// New returns the service.
func New(st *store.Store, id IdentityFromContext, log *slog.Logger, opts ...Option) (*Service, error) {
	if st == nil || id == nil {
		return nil, errors.New("service: a store and an identity source are required")
	}
	if log == nil {
		log = slog.Default()
	}
	s := &Service{st: st, id: id, log: log}
	for _, o := range opts {
		o(s)
	}
	return s, nil
}

// who establishes the caller and refuses anyone but staff.
func (s *Service) who(ctx context.Context) (db.Identity, error) {
	id, err := s.id.Identity(ctx)
	if err != nil {
		return db.Identity{}, err
	}
	return id, staff(id)
}

// ListAlerts implements amlv1.AmlServiceServer.
func (s *Service) ListAlerts(ctx context.Context, req *amlv1.ListAlertsRequest) (*amlv1.ListAlertsResponse, error) {
	id, err := s.who(ctx)
	if err != nil {
		return nil, err
	}
	var f store.Filter
	for _, st := range req.GetStatuses() {
		v, ok := statusFromProto(st)
		if !ok {
			return nil, invalid("statuses", "unknown alert status")
		}
		f.Statuses = append(f.Statuses, v)
	}
	if f.Rule = req.GetRule(); f.Rule != "" && !rulePattern.MatchString(f.Rule) {
		return nil, invalid("rule", "rule is malformed")
	}
	if f.CustomerID = req.GetCustomerId(); f.CustomerID != "" && !idPattern.MatchString(f.CustomerID) {
		return nil, invalid("customer_id", "customer_id is malformed")
	}
	if f.AssignedTo = req.GetAssignedTo(); f.AssignedTo != "" && !staffPattern.MatchString(f.AssignedTo) {
		return nil, invalid("assigned_to", "assigned_to must be user:<id>")
	}
	size := int(req.GetPageSize())
	switch {
	case size < 0 || size > MaxPageSize:
		return nil, invalid("page_size", "page_size must be 0 to 200")
	case size == 0:
		size = DefaultPageSize
	}
	key, err := decodeToken(req.GetPageToken())
	if err != nil {
		return nil, invalid("page_token", "page_token is not one this service issued")
	}
	rows, err := s.st.ListAlerts(ctx, id, f, key, size+1)
	if err != nil {
		return nil, s.fail(ctx, err)
	}
	resp := &amlv1.ListAlertsResponse{}
	if len(rows) > size {
		rows = rows[:size]
		last := rows[size-1]
		resp.NextPageToken = encodeToken(store.PageKey{CreatedAt: last.CreatedAt, ID: last.ID})
	}
	for _, a := range rows {
		resp.Alerts = append(resp.Alerts, alertToProto(a))
	}
	return resp, nil
}

// GetAlert implements amlv1.AmlServiceServer.
func (s *Service) GetAlert(ctx context.Context, req *amlv1.GetAlertRequest) (*amlv1.GetAlertResponse, error) {
	id, err := s.who(ctx)
	if err != nil {
		return nil, err
	}
	if !alertIDPattern.MatchString(req.GetAlertId()) {
		return nil, invalid("alert_id", "alert_id is malformed")
	}
	a, h, err := s.st.GetAlert(ctx, id, req.GetAlertId())
	if err != nil {
		return nil, s.fail(ctx, err)
	}
	resp := &amlv1.GetAlertResponse{Alert: alertToProto(a)}
	for _, e := range h {
		resp.History = append(resp.History, historyToProto(e))
	}
	return resp, nil
}

// AssignAlert implements amlv1.AmlServiceServer.
func (s *Service) AssignAlert(ctx context.Context, req *amlv1.AssignAlertRequest) (*amlv1.AssignAlertResponse, error) {
	id, err := s.who(ctx)
	if err != nil {
		return nil, err
	}
	if !alertIDPattern.MatchString(req.GetAlertId()) {
		return nil, invalid("alert_id", "alert_id is malformed")
	}
	assignee := req.GetAssignee()
	if assignee == "" {
		assignee = id.Actor
	}
	if !staffPattern.MatchString(assignee) {
		return nil, invalid("assignee", "assignee must be user:<id>")
	}
	a, err := s.st.AssignAlert(ctx, id, req.GetAlertId(), assignee)
	if err != nil {
		return nil, s.fail(ctx, err)
	}
	return &amlv1.AssignAlertResponse{Alert: alertToProto(a)}, nil
}

// CloseAlert implements amlv1.AmlServiceServer.
func (s *Service) CloseAlert(ctx context.Context, req *amlv1.CloseAlertRequest) (*amlv1.CloseAlertResponse, error) {
	id, err := s.who(ctx)
	if err != nil {
		return nil, err
	}
	if !alertIDPattern.MatchString(req.GetAlertId()) {
		return nil, invalid("alert_id", "alert_id is malformed")
	}
	reason, ok := closeReasonFromProto(req.GetReason())
	if !ok {
		return nil, invalid("reason", "a close reason is required")
	}
	a, err := s.st.CloseAlert(ctx, id, req.GetAlertId(), reason)
	if err != nil {
		return nil, s.fail(ctx, err)
	}
	return &amlv1.CloseAlertResponse{Alert: alertToProto(a)}, nil
}

// EscalateAlert implements amlv1.AmlServiceServer.
func (s *Service) EscalateAlert(ctx context.Context, req *amlv1.EscalateAlertRequest) (*amlv1.EscalateAlertResponse, error) {
	id, err := s.who(ctx)
	if err != nil {
		return nil, err
	}
	if !alertIDPattern.MatchString(req.GetAlertId()) {
		return nil, invalid("alert_id", "alert_id is malformed")
	}
	a, err := s.st.EscalateAlert(ctx, id, req.GetAlertId())
	if err != nil {
		return nil, s.fail(ctx, err)
	}
	return &amlv1.EscalateAlertResponse{Alert: alertToProto(a)}, nil
}

// fail maps store errors to the contract's statuses. Anything unexpected is
// logged (the error only: it carries no row data) and returned as INTERNAL.
func (s *Service) fail(ctx context.Context, err error) error {
	var se store.StatusError
	switch {
	case errors.Is(err, store.ErrNotFound):
		return newError(codes.NotFound, amlv1.ErrorReason_ERROR_REASON_ALERT_NOT_FOUND, "no such alert", nil)
	case errors.As(err, &se):
		return newError(codes.FailedPrecondition, amlv1.ErrorReason_ERROR_REASON_ALERT_STATUS,
			"the alert's status does not allow this", map[string]string{"status": string(se.Status)})
	case errors.Is(err, store.ErrStatus):
		return newError(codes.FailedPrecondition, amlv1.ErrorReason_ERROR_REASON_ALERT_STATUS,
			"the alert's status does not allow this", nil)
	case errors.Is(err, store.ErrLiveStr):
		return newError(codes.FailedPrecondition, amlv1.ErrorReason_ERROR_REASON_ALERT_HAS_LIVE_STR,
			"the alert has a live STR", nil)
	case errors.Is(err, store.ErrStrState):
		return newError(codes.FailedPrecondition, amlv1.ErrorReason_ERROR_REASON_STR_STATE,
			"the STR's state does not allow this", nil)
	case errors.Is(err, store.ErrSeparation):
		return newError(codes.PermissionDenied, amlv1.ErrorReason_ERROR_REASON_SEPARATION_OF_DUTIES,
			"the drafter may not decide the STR; only the drafter withdraws a draft", nil)
	case errors.Is(err, store.ErrNotOfficer):
		return newError(codes.PermissionDenied, amlv1.ErrorReason_ERROR_REASON_NOT_COMPLIANCE_OFFICER,
			"only a compliance officer may do this", nil)
	case errors.Is(err, store.ErrNotReportable):
		md := map[string]string{}
		var fe *goaml.FieldError
		if errors.As(err, &fe) {
			md["field"] = fe.Path
		}
		return newError(codes.FailedPrecondition, amlv1.ErrorReason_ERROR_REASON_EVIDENCE_NOT_REPORTABLE,
			"the alert's evidence cannot be reported", md)
	case errors.Is(err, store.ErrNoEntity):
		return newError(codes.FailedPrecondition, amlv1.ErrorReason_ERROR_REASON_REPORTING_NOT_CONFIGURED,
			"no reporting entity is configured", nil)
	case errors.Is(err, context.Canceled):
		return newError(codes.Canceled, amlv1.ErrorReason_ERROR_REASON_INTERNAL, "cancelled", nil)
	case errors.Is(err, context.DeadlineExceeded):
		return newError(codes.DeadlineExceeded, amlv1.ErrorReason_ERROR_REASON_INTERNAL, "deadline exceeded", nil)
	}
	s.log.ErrorContext(ctx, "aml: store error", "err", err)
	return errInternal()
}

func encodeToken(k store.PageKey) string {
	return base64.RawURLEncoding.EncodeToString([]byte(k.CreatedAt.UTC().Format(time.RFC3339Nano) + "|" + k.ID))
}

func decodeToken(tok string) (store.PageKey, error) {
	if tok == "" {
		return store.PageKey{}, nil
	}
	b, err := base64.RawURLEncoding.DecodeString(tok)
	if err != nil {
		return store.PageKey{}, err
	}
	at, id, ok := strings.Cut(string(b), "|")
	if !ok || !alertIDPattern.MatchString(id) {
		return store.PageKey{}, errors.New("bad token")
	}
	t, err := time.Parse(time.RFC3339Nano, at)
	if err != nil {
		return store.PageKey{}, err
	}
	return store.PageKey{CreatedAt: t, ID: id}, nil
}

var statuses = map[amlv1.AlertStatus]store.AlertStatus{
	amlv1.AlertStatus_ALERT_STATUS_OPEN:             store.StatusOpen,
	amlv1.AlertStatus_ALERT_STATUS_UNDER_REVIEW:     store.StatusUnderReview,
	amlv1.AlertStatus_ALERT_STATUS_CLOSED_NO_ACTION: store.StatusClosedNoAction,
	amlv1.AlertStatus_ALERT_STATUS_ESCALATED:        store.StatusEscalated,
}

var closeReasons = map[amlv1.CloseReason]store.CloseReason{
	amlv1.CloseReason_CLOSE_REASON_FALSE_POSITIVE:       "false_positive",
	amlv1.CloseReason_CLOSE_REASON_EXPLAINED_BY_PROFILE: "explained_by_profile",
	amlv1.CloseReason_CLOSE_REASON_DUPLICATE:            "duplicate",
	amlv1.CloseReason_CLOSE_REASON_LOW_RISK:             "low_risk",
}

var kinds = map[string]amlv1.AlertEventKind{
	"raised": amlv1.AlertEventKind_ALERT_EVENT_KIND_RAISED, "extended": amlv1.AlertEventKind_ALERT_EVENT_KIND_EXTENDED,
	"assigned": amlv1.AlertEventKind_ALERT_EVENT_KIND_ASSIGNED, "closed": amlv1.AlertEventKind_ALERT_EVENT_KIND_CLOSED,
	"escalated": amlv1.AlertEventKind_ALERT_EVENT_KIND_ESCALATED, "reopened": amlv1.AlertEventKind_ALERT_EVENT_KIND_REOPENED,
}

func statusFromProto(s amlv1.AlertStatus) (store.AlertStatus, bool) {
	v, ok := statuses[s]
	return v, ok
}

func statusToProto(s store.AlertStatus) amlv1.AlertStatus {
	for k, v := range statuses {
		if v == s {
			return k
		}
	}
	return amlv1.AlertStatus_ALERT_STATUS_UNSPECIFIED
}

func closeReasonFromProto(r amlv1.CloseReason) (store.CloseReason, bool) {
	v, ok := closeReasons[r]
	return v, ok
}

func closeReasonToProto(r store.CloseReason) amlv1.CloseReason {
	for k, v := range closeReasons {
		if v == r {
			return k
		}
	}
	return amlv1.CloseReason_CLOSE_REASON_UNSPECIFIED
}

func alertToProto(a store.Alert) *amlv1.Alert {
	out := &amlv1.Alert{AlertId: a.ID, Rule: a.Rule, CustomerId: a.CustomerID, CustomerIds: a.CustomerIds,
		WindowStart: timestamppb.New(a.WindowStart), WindowEnd: timestamppb.New(a.WindowEnd),
		EvidenceEventIds: a.EvidenceIds, EvidenceTruncated: a.EvidenceTruncated, Reason: a.Reason,
		Version: a.Version, Status: statusToProto(a.Status), AssignedTo: a.AssignedTo.String,
		CreatedAt: timestamppb.New(a.CreatedAt), UpdatedAt: timestamppb.New(a.UpdatedAt)}
	if a.CloseReason.Valid {
		out.CloseReason = closeReasonToProto(a.CloseReason.AmlCloseReason)
	}
	return out
}

func historyToProto(h store.HistoryEntry) *amlv1.AlertEvent {
	out := &amlv1.AlertEvent{Kind: kinds[string(h.Kind)], ToStatus: statusToProto(h.ToStatus), Version: h.Version,
		AssignedTo: h.AssignedTo.String, Service: h.Service, Actor: h.Actor, At: timestamppb.New(h.At)}
	if h.FromStatus.Valid {
		out.FromStatus = statusToProto(h.FromStatus.AmlAlertStatus)
	}
	if h.CloseReason.Valid {
		out.CloseReason = closeReasonToProto(h.CloseReason.AmlCloseReason)
	}
	return out
}
