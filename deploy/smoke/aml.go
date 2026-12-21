package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	amlv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/aml/v1"
	paymentsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/payments/v1"
)

// alertLister lists the structuring alerts on one customer, as some member
// of staff would see them.
type alertLister func(ctx context.Context, customerID string) ([]*amlv1.Alert, error)

// staffAPIAlerts reads alerts from the AML service as the staff API does
// (its certificate, a person as the actor), without Kong or a token.
func staffAPIAlerts(ctx context.Context, customerID string) ([]*amlv1.Alert, error) {
	conn, err := dial("staffapi", "aml:9090", "aml")
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close() }()
	r, err := amlv1.NewAmlServiceClient(conn).ListAlerts(actor(ctx, "x-mizan-actor", "user:smoke-analyst"),
		&amlv1.ListAlertsRequest{Rule: "structuring", CustomerId: customerID, PageSize: 10})
	if err != nil {
		return nil, fmt.Errorf("ListAlerts: %w", err)
	}
	return r.GetAlerts(), nil
}

// amlAlert waits for the AML service to raise a structuring alert on
// target, read through list (who names the reader), and checks that every
// structuring transfer in pays is in its evidence.
func amlAlert(ctx context.Context, list alertLister, who string, pays []*paymentsv1.Payment, target *customer) (*amlv1.Alert, error) {
	step("aml.ListAlerts (%s): a structuring alert on %s (%s)", who, target.name, target.id)
	var alert *amlv1.Alert
	err := poll(ctx, 45*time.Second, time.Second, func() (bool, string, error) {
		alerts, err := list(ctx, target.id)
		if err != nil {
			return false, "", err
		}
		if len(alerts) > 0 {
			alert = alerts[0]
		}
		return alert != nil, "no structuring alert yet", nil
	})
	if err != nil {
		return nil, err
	}
	outf("alert %s rule=%s status=%s customer=%s window %s .. %s evidence=%d\nreason: %s\n", alert.GetAlertId(),
		alert.GetRule(), alert.GetStatus(), alert.GetCustomerId(), alert.GetWindowStart().AsTime().UTC().Format(time.RFC3339),
		alert.GetWindowEnd().AsTime().UTC().Format(time.RFC3339), len(alert.GetEvidenceEventIds()), alert.GetReason())
	// Every structuring transfer must be in the evidence (movement ids are
	// <payment id>:in), unless the evidence was cut short.
	if !alert.GetEvidenceTruncated() {
		have := strings.Join(alert.GetEvidenceEventIds(), " ")
		for _, p := range pays {
			if p.GetAmountMinor() == structMinor && !strings.Contains(have, p.GetId()+":in") {
				return nil, fmt.Errorf("alert %s: payment %s is not in its evidence", alert.GetAlertId(), p.GetId())
			}
		}
	}
	return alert, nil
}

// triageDraft waits for the triage worker (compose runs it on the fake
// model unless TRIAGE_MODEL=deepseek) to store its advisory draft for the
// alert, and reads it as the staff API does. The draft never changes the
// alert: its status is checked unchanged.
func triageDraft(ctx context.Context, alert *amlv1.Alert) error {
	step("aml.GetTriageDraft (as staffapi, user:smoke-analyst): the triage worker's draft for alert %s", alert.GetAlertId())
	conn, err := dial("staffapi", "aml:9090", "aml")
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	c := amlv1.NewAmlServiceClient(conn)
	var r *amlv1.GetTriageDraftResponse
	err = poll(ctx, 90*time.Second, 2*time.Second, func() (bool, string, error) {
		var err error
		r, err = c.GetTriageDraft(actor(ctx, "x-mizan-actor", "user:smoke-analyst"),
			&amlv1.GetTriageDraftRequest{AlertId: alert.GetAlertId()})
		if status.Code(err) == codes.NotFound {
			return false, "no draft yet", nil
		}
		if err != nil {
			return false, "", fmt.Errorf("GetTriageDraft: %w", err)
		}
		return true, "", nil
	})
	if err != nil {
		return err
	}
	d := r.GetDraft()
	outf("draft model=%s prompt=%s outcome=%s risk=%s action=%s confidence=%.2f stale=%t\n", d.GetModel(), d.GetPromptVersion(),
		d.GetOutcome(), d.GetRiskLevel(), d.GetRecommendedAction(), d.GetConfidence(), r.GetStale())
	a, err := c.GetAlert(actor(ctx, "x-mizan-actor", "user:smoke-analyst"), &amlv1.GetAlertRequest{AlertId: alert.GetAlertId()})
	if err != nil {
		return fmt.Errorf("GetAlert: %w", err)
	}
	if a.GetAlert().GetStatus() != alert.GetStatus() {
		return fmt.Errorf("alert %s: status %s after the draft, was %s: a draft must not change the alert",
			alert.GetAlertId(), a.GetAlert().GetStatus(), alert.GetStatus())
	}
	return nil
}
