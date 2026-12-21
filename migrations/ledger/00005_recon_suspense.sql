-- Reconciliation breaks to suspense (P8.2, issue #141): the recon_suspense
-- code and recon's own suspense account. Additive to 00001; see
-- docs/design/reconciliation.md ("Breaks to suspense", "Needed elsewhere"
-- 6 and 8).
--
-- recon may post only recon_suspense, only as a posted transaction, and only
-- on settlement and suspense accounts: a leaked recon certificate cannot
-- touch a customer account. suspense:recon:AED keeps recon's items apart
-- from suspense:AED, which payments (held inbound payments) and cards
-- (chargebacks) share. Its id differs per environment; cmd/eod and cmd/recon
-- take it as SUSPENSE_ACCOUNT_ID.

-- +goose Up
-- +goose StatementBegin
DO $$
BEGIN
  IF current_user <> 'mizan_ledger_owner' THEN
    RAISE EXCEPTION 'ledger migrations must run as mizan_ledger_owner, not %', current_user;
  END IF;
END $$;
-- +goose StatementEnd

INSERT INTO ledger.txn_codes VALUES
 ('recon_suspense', 'Reconciliation break moved to suspense by maker-checker, or its reversal when the break is resolved', '{recon}', '{posted}', '{settlement,suspense}');

-- Opened like the accounts 00001 seeds: by the migration identity, audited
-- by the accounts trigger (account.opened).
SELECT set_config('mizan.service', 'migration', true), set_config('mizan.actor', 'system:migration', true);
INSERT INTO ledger.accounts (id, code, type, account_class, currency, is_hot) VALUES
  (gen_random_uuid(), 'suspense:recon:AED', 'liability', 'suspense', 'AED', false);

-- +goose Down
-- Fails, as it should, once the account or the code has been used: entries
-- and transactions are append-only. The account.opened audit row stays.
DELETE FROM ledger.accounts WHERE code = 'suspense:recon:AED';
DELETE FROM ledger.txn_codes WHERE code = 'recon_suspense';
