-- Transaction codes for the cards, product and payments services, and the
-- cards caller. Additive to 00001; see the PRs for cards, products, payments.

-- +goose Up
-- +goose StatementBegin
DO $$
BEGIN
  IF current_user <> 'mizan_ledger_owner' THEN
    RAISE EXCEPTION 'ledger migrations must run as mizan_ledger_owner, not %', current_user;
  END IF;
END $$;
-- +goose StatementEnd


-- Cards (PR #132). cards joins the services that may post the card codes
-- (payments keeps them); card_capture is a posted capture with no open hold.
UPDATE ledger.txn_codes SET allowed_services = allowed_services || '{cards}'
WHERE code IN ('card_auth', 'card_refund', 'chargeback') AND NOT ('cards' = ANY (allowed_services));

INSERT INTO ledger.txn_codes VALUES
 ('card_capture',              'Card capture honoured without an open hold (late, over the hold, after a stand-in)', '{cards}',    '{posted}', '{customer,settlement,suspense}'),
 -- Products (PR #131).
 ('wakala_closure',            'Wakala early closure: reserves to savings, savings to the current account',          '{product}',  '{posted}', '{customer}'),
 ('murabaha_early_settlement', 'Murabaha early settlement: outstanding less the rebate (ibra'')',                    '{product}',  '{posted}', '{customer}'),
 -- Payments (PR #134).
 ('payment_suspense',          'Inbound payment held in suspense while compliance reviews it, or released from it',  '{payments}', '{posted}', '{customer,settlement,suspense}');

-- +goose Down
DELETE FROM ledger.txn_codes WHERE code IN
  ('card_capture', 'wakala_closure', 'murabaha_early_settlement', 'payment_suspense');
UPDATE ledger.txn_codes SET allowed_services = array_remove(allowed_services, 'cards')
WHERE code IN ('card_auth', 'card_refund', 'chargeback');
