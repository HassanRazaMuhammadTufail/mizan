package service

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"google.golang.org/genproto/googleapis/type/date"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"

	customersv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/customers/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/customerserr"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/envelope"
)

// MinAge is the youngest a customer may be when created.
const MinAge = 18

// The shapes the migration's CHECK constraints accept, checked here first so
// a bad field is named in the error rather than reported as a constraint.
var (
	idempotencyKeyPattern = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,128}$`)
	nationalityPattern    = regexp.MustCompile(`^[A-Z]{2}$`)
	mobilePattern         = regexp.MustCompile(`^\+[1-9][0-9]{7,14}$`)
	emailPattern          = regexp.MustCompile(`^[^@\s]+@[^@\s]+\.[a-z]{2,}$`)
)

// invalid is INVALID_ARGUMENT naming the field. The value is never echoed.
func invalid(field, desc string) error {
	return customerserr.WithMetadata(codes.InvalidArgument, customersv1.ErrorReason_ERROR_REASON_INVALID_REQUEST,
		field+": "+desc, map[string]string{"field": field})
}

func parseID(field, s string) (uuid.UUID, error) {
	u, err := uuid.Parse(s)
	if err != nil || u == uuid.Nil || len(s) != 36 {
		return uuid.Nil, invalid(field, "must be a UUID")
	}
	return u, nil
}

// createInput is a validated, normalised CreateCustomerRequest.
type createInput struct {
	fullName    string
	dateOfBirth time.Time
	nationality string
	mobile      string
	email       string
	emiratesID  string // 15 digits
}

func validateCreate(req *customersv1.CreateCustomerRequest, now time.Time) (createInput, error) {
	var in createInput
	if !idempotencyKeyPattern.MatchString(req.GetIdempotencyKey()) {
		return in, invalid("idempotency_key", "1 to 128 of A-Z a-z 0-9 _ . : -")
	}
	in.fullName = strings.Join(strings.Fields(req.GetFullName()), " ")
	if n := utf8.RuneCountInString(in.fullName); n == 0 || n > 200 || len(in.fullName) > 800 ||
		!utf8.ValidString(in.fullName) || strings.IndexFunc(in.fullName, unicode.IsControl) >= 0 {
		return in, invalid("full_name", "1 to 200 printable characters")
	}
	dob, err := toDate(req.GetDateOfBirth())
	if err != nil {
		return in, invalid("date_of_birth", "a valid date")
	}
	if dob.Year() < 1900 || dob.AddDate(MinAge, 0, 0).After(now) {
		return in, invalid("date_of_birth", fmt.Sprintf("customer must be at least %d", MinAge))
	}
	in.dateOfBirth = dob
	in.nationality = req.GetNationality()
	if !nationalityPattern.MatchString(in.nationality) {
		return in, invalid("nationality", "ISO 3166-1 alpha-2 code, upper case")
	}
	in.mobile = req.GetMobile()
	if !mobilePattern.MatchString(in.mobile) {
		return in, invalid("mobile", "E.164, for example +971501234567")
	}
	in.email = strings.ToLower(strings.TrimSpace(req.GetEmail()))
	if len(in.email) > 254 || !emailPattern.MatchString(in.email) {
		return in, invalid("email", "an email address")
	}
	in.emiratesID, err = envelope.NormaliseEmiratesID(req.GetEmiratesId())
	if err != nil {
		return in, invalid("emirates_id", envelope.ErrEmiratesID.Error())
	}
	return in, nil
}

func toDate(d *date.Date) (time.Time, error) {
	if d == nil {
		return time.Time{}, fmt.Errorf("missing")
	}
	t := time.Date(int(d.GetYear()), time.Month(d.GetMonth()), int(d.GetDay()), 0, 0, 0, 0, time.UTC)
	if t.Year() != int(d.GetYear()) || int(t.Month()) != int(d.GetMonth()) || t.Day() != int(d.GetDay()) {
		return time.Time{}, fmt.Errorf("not a calendar date")
	}
	return t, nil
}

// requestHash tells a replay from a reused idempotency key: SHA-256 of the
// request's deterministic protobuf encoding with idempotency_key cleared and
// the Emirates ID number replaced by its blind index MAC. The number itself
// never enters the hash, so the stored hash cannot be used to test guesses
// without the index key in OpenBao. Two spellings of one number (with and
// without hyphens) hash alike.
func requestHash(req *customersv1.CreateCustomerRequest, emiratesIDMAC []byte) ([]byte, error) {
	c, ok := proto.Clone(req).(*customersv1.CreateCustomerRequest)
	if !ok {
		return nil, fmt.Errorf("clone request")
	}
	c.IdempotencyKey = ""
	c.EmiratesId = hex.EncodeToString(emiratesIDMAC)
	b, err := proto.MarshalOptions{Deterministic: true}.Marshal(c)
	if err != nil {
		return nil, fmt.Errorf("encode request: %w", err)
	}
	sum := sha256.Sum256(b)
	return sum[:], nil
}

// reasonPattern is the shape of a rejection reason code, as the migration's
// CHECK requires: a code, never free text.
var reasonPattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
