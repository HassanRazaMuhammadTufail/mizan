package service

import (
	"context"
	"encoding/hex"
	"errors"
	"regexp"
	"unicode/utf8"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/types/known/timestamppb"

	amlv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/aml/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
)

// MaxNarrative is the longest narrative, in characters (the column's CHECK).
const MaxNarrative = 3000

// MaxStrs is how many cases ListStrs returns.
const MaxStrs = 200

var typologyPattern = regexp.MustCompile(`^[A-Z0-9_]{1,20}$`)

// DraftStr implements amlv1.AmlServiceServer.
func (s *Service) DraftStr(ctx context.Context, req *amlv1.DraftStrRequest) (*amlv1.DraftStrResponse, error) {
	id, err := s.who(ctx)
	if err != nil {
		return nil, err
	}
	if !alertIDPattern.MatchString(req.GetAlertId()) {
		return nil, invalid("alert_id", "alert_id is malformed")
	}
	if !typologyPattern.MatchString(req.GetTypology()) {
		return nil, invalid("typology", "typology must be 1 to 20 of A-Z, 0-9 and _")
	}
	if !validNarrative(req.GetNarrative()) {
		return nil, invalid("narrative", "narrative must be 1 to 3000 characters, with no control characters but newline and tab")
	}
	c, err := s.st.DraftStr(ctx, id, req.GetAlertId(), req.GetTypology(), req.GetNarrative())
	if err != nil {
		return nil, s.fail(ctx, err)
	}
	return &amlv1.DraftStrResponse{Str: strToProto(c)}, nil
}

// GetStr implements amlv1.AmlServiceServer.
func (s *Service) GetStr(ctx context.Context, req *amlv1.GetStrRequest) (*amlv1.GetStrResponse, error) {
	id, strID, err := s.strCall(ctx, req.GetStrId())
	if err != nil {
		return nil, err
	}
	c, xs, err := s.st.GetStr(ctx, id, strID)
	if err != nil {
		return nil, s.failStr(ctx, err)
	}
	resp := &amlv1.GetStrResponse{Str: strToProto(c)}
	for _, x := range xs {
		resp.Exports = append(resp.Exports, &amlv1.StrExport{XmlSha256: hex.EncodeToString(x.XmlSha256),
			XmlBytes: x.XmlBytes, ExportedBy: x.ExportedBy, ExportedAt: timestamppb.New(x.ExportedAt)})
	}
	return resp, nil
}

// ListStrs implements amlv1.AmlServiceServer.
func (s *Service) ListStrs(ctx context.Context, req *amlv1.ListStrsRequest) (*amlv1.ListStrsResponse, error) {
	id, err := s.who(ctx)
	if err != nil {
		return nil, err
	}
	f := store.StrFilter{AlertID: req.GetAlertId()}
	if f.AlertID != "" && !alertIDPattern.MatchString(f.AlertID) {
		return nil, invalid("alert_id", "alert_id is malformed")
	}
	for _, st := range req.GetStates() {
		v, ok := strStates[st]
		if !ok {
			return nil, invalid("states", "unknown STR state")
		}
		f.States = append(f.States, v)
	}
	cs, err := s.st.ListStrs(ctx, id, f, MaxStrs)
	if err != nil {
		return nil, s.fail(ctx, err)
	}
	resp := &amlv1.ListStrsResponse{}
	for _, c := range cs {
		resp.Strs = append(resp.Strs, strToProto(c))
	}
	return resp, nil
}

// ApproveStr implements amlv1.AmlServiceServer.
func (s *Service) ApproveStr(ctx context.Context, req *amlv1.ApproveStrRequest) (*amlv1.ApproveStrResponse, error) {
	id, strID, err := s.strCall(ctx, req.GetStrId())
	if err != nil {
		return nil, err
	}
	c, err := s.st.ApproveStr(ctx, id, strID)
	if err != nil {
		return nil, s.failStr(ctx, err)
	}
	return &amlv1.ApproveStrResponse{Str: strToProto(c)}, nil
}

// RejectStr implements amlv1.AmlServiceServer.
func (s *Service) RejectStr(ctx context.Context, req *amlv1.RejectStrRequest) (*amlv1.RejectStrResponse, error) {
	id, strID, err := s.strCall(ctx, req.GetStrId())
	if err != nil {
		return nil, err
	}
	reason, ok := endReasons[req.GetReason()]
	if !ok {
		return nil, invalid("reason", "a reason is required")
	}
	c, err := s.st.RejectStr(ctx, id, strID, reason)
	if err != nil {
		return nil, s.failStr(ctx, err)
	}
	return &amlv1.RejectStrResponse{Str: strToProto(c)}, nil
}

// WithdrawStr implements amlv1.AmlServiceServer.
func (s *Service) WithdrawStr(ctx context.Context, req *amlv1.WithdrawStrRequest) (*amlv1.WithdrawStrResponse, error) {
	id, strID, err := s.strCall(ctx, req.GetStrId())
	if err != nil {
		return nil, err
	}
	reason, ok := endReasons[req.GetReason()]
	if !ok {
		return nil, invalid("reason", "a reason is required")
	}
	c, err := s.st.WithdrawStr(ctx, id, strID, reason)
	if err != nil {
		return nil, s.failStr(ctx, err)
	}
	return &amlv1.WithdrawStrResponse{Str: strToProto(c)}, nil
}

// ExportStr implements amlv1.AmlServiceServer.
func (s *Service) ExportStr(ctx context.Context, req *amlv1.ExportStrRequest) (*amlv1.ExportStrResponse, error) {
	id, strID, err := s.strCall(ctx, req.GetStrId())
	if err != nil {
		return nil, err
	}
	if s.entity.RentityID <= 0 {
		return nil, s.fail(ctx, store.ErrNoEntity)
	}
	x, err := s.st.ExportStr(ctx, id, strID, s.entity)
	if err != nil {
		return nil, s.failStr(ctx, err)
	}
	return &amlv1.ExportStrResponse{Str: strToProto(x.Str), Xml: x.XML, XmlSha256: hex.EncodeToString(x.SHA256[:])}, nil
}

// strCall establishes a staff caller and parses the case id.
func (s *Service) strCall(ctx context.Context, raw string) (db.Identity, uuid.UUID, error) {
	id, err := s.who(ctx)
	if err != nil {
		return id, uuid.Nil, err
	}
	strID, err := uuid.Parse(raw)
	if err != nil || len(raw) != 36 {
		return id, uuid.Nil, invalid("str_id", "str_id must be a UUID")
	}
	return id, strID, nil
}

// failStr is fail, with NOT_FOUND meaning the STR.
func (s *Service) failStr(ctx context.Context, err error) error {
	if errors.Is(err, store.ErrNotFound) {
		return newError(codes.NotFound, amlv1.ErrorReason_ERROR_REASON_STR_NOT_FOUND, "no such STR", nil)
	}
	return s.fail(ctx, err)
}

// validNarrative: the rules of the column's CHECK and of the goAML
// builder's text, so a narrative that passes here is never refused later.
func validNarrative(s string) bool {
	if !utf8.ValidString(s) || s == "" {
		return false
	}
	n, blank := 0, true
	for _, r := range s {
		n++
		switch {
		case r == '\n' || r == '\t':
			continue
		case r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f):
			return false
		case r == 0xFFFE || r == 0xFFFF || (r >= 0xFDD0 && r <= 0xFDEF) || r == utf8.RuneError:
			return false
		case r != ' ' && r != '\r':
			blank = false
		}
	}
	return n <= MaxNarrative && !blank
}

var strStates = map[amlv1.StrState]store.StrState{
	amlv1.StrState_STR_STATE_DRAFTED:   store.StrDrafted,
	amlv1.StrState_STR_STATE_APPROVED:  store.StrApproved,
	amlv1.StrState_STR_STATE_REJECTED:  store.StrRejected,
	amlv1.StrState_STR_STATE_WITHDRAWN: store.StrWithdrawn,
	amlv1.StrState_STR_STATE_EXPORTED:  store.StrExported,
}

var endReasons = map[amlv1.StrEndReason]store.StrEndReason{
	amlv1.StrEndReason_STR_END_REASON_INSUFFICIENT_EVIDENCE: "insufficient_evidence",
	amlv1.StrEndReason_STR_END_REASON_NOT_SUSPICIOUS:        "not_suspicious",
	amlv1.StrEndReason_STR_END_REASON_NEEDS_REWORK:          "needs_rework",
	amlv1.StrEndReason_STR_END_REASON_DUPLICATE:             "duplicate",
	amlv1.StrEndReason_STR_END_REASON_DRAFTED_IN_ERROR:      "drafted_in_error",
}

func strToProto(c store.Str) *amlv1.StrCase {
	out := &amlv1.StrCase{StrId: c.ID.String(), AlertId: c.AlertID, Typology: c.Typology, Narrative: c.Narrative,
		AlertReason: c.AlertReason, EvidenceEventIds: c.EvidenceIds, DraftedBy: c.DraftedBy,
		DraftedAt: timestamppb.New(c.DraftedAt), ApprovedBy: c.ApprovedBy.String, DecidedBy: c.DecidedBy.String}
	for k, v := range strStates {
		if v == c.State {
			out.State = k
		}
	}
	if c.EndReason.Valid {
		for k, v := range endReasons {
			if v == c.EndReason.AmlStrEndReason {
				out.EndReason = k
			}
		}
	}
	if c.ApprovedAt.Valid {
		out.ApprovedAt = timestamppb.New(c.ApprovedAt.Time)
	}
	if c.DecidedAt.Valid {
		out.DecidedAt = timestamppb.New(c.DecidedAt.Time)
	}
	if c.ExportedAt.Valid {
		out.ExportedAt = timestamppb.New(c.ExportedAt.Time)
	}
	return out
}
