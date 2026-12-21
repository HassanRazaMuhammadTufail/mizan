-- Rule tests for ledger schema v2. Run as a superuser on a ledger database
-- freshly built by bootstrap and the goose migrations (run-schema-tests.sh).
-- Every check asserts the exact SQLSTATE and, where there is one, the
-- constraint name or message. A test that fails for a different reason FAILS.
-- The last statement raises an error if any check failed.

\set QUIET on
\pset tuples_only on
\pset format unaligned

-- ---------------------------------------------------------------------------
-- Test harness (not part of the schema)
-- ---------------------------------------------------------------------------
CREATE SCHEMA harness;
GRANT USAGE ON SCHEMA harness TO PUBLIC;
CREATE TABLE harness.results (
  id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  name text, expected text, got text, pass boolean);
CREATE TABLE harness.vars (name text PRIMARY KEY, id uuid);
GRANT SELECT, INSERT ON harness.results, harness.vars TO PUBLIC;

CREATE FUNCTION harness.v(p text) RETURNS uuid LANGUAGE sql AS
  $$ SELECT id FROM harness.vars WHERE name = p $$;
CREATE FUNCTION harness.acc(p text) RETURNS uuid LANGUAGE sql AS
  $$ SELECT id FROM ledger.accounts WHERE code = p $$;
CREATE FUNCTION harness.keep(p text, p_id uuid) RETURNS uuid LANGUAGE sql AS
  $$ INSERT INTO harness.vars VALUES (p, p_id) RETURNING id $$;
CREATE FUNCTION harness.must(p_ok boolean, p_what text) RETURNS void LANGUAGE plpgsql AS $$
BEGIN
  IF p_ok IS NOT TRUE THEN RAISE EXCEPTION 'assertion failed: %', p_what; END IF;
END $$;
CREATE FUNCTION harness.as_identity(p_service text, p_actor text) RETURNS void LANGUAGE sql AS $$
  SELECT set_config('mizan.service', p_service, false), set_config('mizan.actor', p_actor, false);
$$;

-- Posts one transaction the way the service will: lock, insert, entries,
-- then force the commit-time checks to run now.
CREATE FUNCTION harness.post(p_code text, p_kind ledger.txn_kind, p_legs jsonb,
                             p_opts jsonb DEFAULT '{}') RETURNS uuid
LANGUAGE plpgsql AS $$
DECLARE
  v_id  uuid := gen_random_uuid();
  v_ids uuid[];
  l     jsonb;
BEGIN
  SELECT coalesce(array_agg(a.id), '{}') INTO v_ids
  FROM jsonb_array_elements(p_legs) x JOIN ledger.accounts a ON a.code = x ->> 'acc';
  PERFORM ledger.lock_accounts(v_ids, (p_opts ->> 'pending_id')::uuid);
  INSERT INTO ledger.transactions (id, kind, code, idempotency_key, request_hash, pending_id,
                                   expires_at, reverses_id, description, external_ref, counterparty_ref)
  VALUES (v_id, p_kind, p_code, coalesce(p_opts ->> 'key', v_id::text),
          sha256(convert_to(p_legs::text, 'UTF8')), (p_opts ->> 'pending_id')::uuid,
          (p_opts ->> 'expires_at')::timestamptz, (p_opts ->> 'reverses_id')::uuid,
          p_opts ->> 'description', p_opts ->> 'external_ref', p_opts ->> 'counterparty_ref');
  FOR l IN SELECT * FROM jsonb_array_elements(p_legs) LOOP
    INSERT INTO ledger.entries (transaction_id, account_id, currency, side, amount)
    SELECT v_id, a.id, coalesce(l ->> 'cur', a.currency), (l ->> 'side')::ledger.entry_side,
           (l ->> 'amt')::bigint
    FROM ledger.accounts a WHERE a.code = l ->> 'acc';
  END LOOP;
  EXECUTE 'SET CONSTRAINTS ALL IMMEDIATE';
  EXECUTE 'SET CONSTRAINTS ALL DEFERRED';
  RETURN v_id;
END $$;

-- Shorthand for a two-leg movement: debit p_from, credit p_to.
CREATE FUNCTION harness.move(p_code text, p_kind ledger.txn_kind, p_from text, p_to text,
                             p_amt bigint, p_opts jsonb DEFAULT '{}') RETURNS uuid
LANGUAGE sql AS $$
  SELECT harness.post(p_code, p_kind, jsonb_build_array(
    jsonb_build_object('acc', p_from, 'side', 'debit',  'amt', p_amt),
    jsonb_build_object('acc', p_to,   'side', 'credit', 'amt', p_amt)), p_opts);
$$;

-- Runs p_sql; records PASS only if it fails with p_state (and p_detail as
-- the constraint name or part of the message), or succeeds when p_state is NULL.
CREATE FUNCTION harness.check(p_name text, p_sql text, p_state text DEFAULT NULL,
                              p_detail text DEFAULT NULL) RETURNS void
LANGUAGE plpgsql AS $$
DECLARE
  v_state text; v_msg text; v_con text;
BEGIN
  BEGIN
    EXECUTE p_sql;
    v_state := '00000'; v_msg := 'ok';
  EXCEPTION WHEN OTHERS THEN
    GET STACKED DIAGNOSTICS v_state = RETURNED_SQLSTATE, v_msg = MESSAGE_TEXT, v_con = CONSTRAINT_NAME;
  END;
  INSERT INTO harness.results (name, expected, got, pass) VALUES (
    p_name,
    coalesce(p_state, 'ok') || coalesce(' ' || p_detail, ''),
    v_state || ' ' || coalesce(nullif(v_con, ''), v_msg),
    CASE WHEN p_state IS NULL THEN v_state = '00000'
         ELSE v_state = p_state AND (p_detail IS NULL OR v_con = p_detail OR v_msg LIKE '%' || p_detail || '%')
    END);
END $$;
GRANT EXECUTE ON ALL FUNCTIONS IN SCHEMA harness TO PUBLIC;

-- ---------------------------------------------------------------------------
-- Setup, as the ledger service
-- ---------------------------------------------------------------------------
SET ROLE mizan_ledger_app;
SELECT harness.as_identity('payments', 'user:ops1');

INSERT INTO ledger.accounts (id, code, type, account_class, currency, customer_id, balance_limit) VALUES
  (gen_random_uuid(), 'cust:A:AED', 'liability', 'customer', 'AED', gen_random_uuid(), 'debits_within_credits'),
  (gen_random_uuid(), 'cust:B:AED', 'liability', 'customer', 'AED', gen_random_uuid(), 'debits_within_credits'),
  (gen_random_uuid(), 'cust:C:AED', 'liability', 'customer', 'AED', gen_random_uuid(), 'debits_within_credits'),
  (gen_random_uuid(), 'cust:F:AED', 'liability', 'customer', 'AED', gen_random_uuid(), 'debits_within_credits'),
  (gen_random_uuid(), 'cust:G:AED', 'liability', 'customer', 'AED', gen_random_uuid(), 'debits_within_credits'),
  (gen_random_uuid(), 'cust:Z:AED', 'liability', 'customer', 'AED', gen_random_uuid(), 'debits_within_credits'),
  (gen_random_uuid(), 'cust:U:USD', 'liability', 'customer', 'USD', gen_random_uuid(), 'debits_within_credits');

SELECT harness.keep('F_A', harness.move('payment_in', 'posted', 'settlement:aani:AED', 'cust:A:AED', 100000));
SELECT harness.keep('F_B', harness.move('payment_in', 'posted', 'settlement:aani:AED', 'cust:B:AED', 50000));
SELECT harness.keep('F_C', harness.move('payment_in', 'posted', 'settlement:aani:AED', 'cust:C:AED', 20000));
SELECT harness.keep('F_F', harness.move('payment_in', 'posted', 'settlement:aani:AED', 'cust:F:AED', 10000));
SELECT harness.keep('F_G', harness.move('payment_in', 'posted', 'settlement:aani:AED', 'cust:G:AED', 10000));
-- A transfer with a fee to the hot fee account.
SELECT harness.post('transfer', 'posted', '[
  {"acc":"cust:A:AED","side":"debit","amt":1200},
  {"acc":"cust:B:AED","side":"credit","amt":1000},
  {"acc":"income:fees:AED","side":"credit","amt":200}]');

-- ---------------------------------------------------------------------------
-- R1 balanced, complete transactions
-- ---------------------------------------------------------------------------
SELECT harness.check('R1 unbalanced transaction', $q$ SELECT harness.post('payment_in','posted','[
  {"acc":"settlement:aani:AED","side":"debit","amt":1000},{"acc":"cust:A:AED","side":"credit","amt":900}]') $q$,
  'ML001', 'does not balance');
SELECT harness.check('R1 one-leg transaction', $q$ SELECT harness.post('transfer','posted','[
  {"acc":"cust:A:AED","side":"debit","amt":100}]') $q$, 'ML002', 'at least 2');
SELECT harness.check('R1 transaction with no entries', $q$ SELECT harness.post('transfer','posted','[]') $q$,
  'ML002', 'has 0 entries');
SELECT harness.check('R1 entry added to an earlier transaction', $q$
  INSERT INTO ledger.entries (transaction_id, account_id, currency, side, amount)
  VALUES (harness.v('F_A'), harness.acc('cust:A:AED'), 'AED', 'credit', 1) $q$, 'ML007');

-- ---------------------------------------------------------------------------
-- R4 funds checks, R5 holds
-- ---------------------------------------------------------------------------
SELECT harness.check('R4 overdraft', $q$ SELECT harness.move('transfer','posted','cust:A:AED','cust:B:AED',200000) $q$,
  '23514', 'debits_within_credits');
SELECT harness.keep('H1', harness.move('card_auth', 'pending', 'cust:A:AED', 'settlement:cards:AED', 90000));
SELECT harness.check('R4 pending debit counts against funds', $q$
  SELECT harness.move('transfer','posted','cust:A:AED','cust:B:AED',20000) $q$, '23514', 'debits_within_credits');
SELECT harness.check('R5 settle a hold in full', $q$
  SELECT harness.move('card_auth','post_pending','cust:A:AED','settlement:cards:AED',90000,
                      jsonb_build_object('pending_id', harness.v('H1'))) $q$);
SELECT harness.check('R5 settle the same hold twice', $q$
  SELECT harness.move('card_auth','post_pending','cust:A:AED','settlement:cards:AED',90000,
                      jsonb_build_object('pending_id', harness.v('H1'))) $q$, '23505', 'one_resolution_per_pending');
SELECT harness.keep('H2', harness.move('card_auth', 'pending', 'cust:B:AED', 'settlement:cards:AED', 5000));
SELECT harness.check('R5 settle more than the hold', $q$
  SELECT harness.move('card_auth','post_pending','cust:B:AED','settlement:cards:AED',6000,
                      jsonb_build_object('pending_id', harness.v('H2'))) $q$, 'ML003', 'exceeds the pending amount');
SELECT harness.check('R5 partial capture', $q$
  SELECT harness.move('card_auth','post_pending','cust:B:AED','settlement:cards:AED',3000,
                      jsonb_build_object('pending_id', harness.v('H2'))) $q$);
SELECT harness.check('R5 partial capture releases the remainder', $q$
  SELECT harness.must(debits_pending = 0 AND available_balance = 50000 + 1000 - 3000, 'B balances')
  FROM ledger.account_balances WHERE code = 'cust:B:AED' $q$);
SELECT harness.keep('H3', harness.move('card_auth', 'pending', 'cust:B:AED', 'settlement:cards:AED', 100));
SELECT harness.check('R5 void a hold that is not pending', $q$
  INSERT INTO ledger.transactions (id, kind, code, idempotency_key, request_hash, pending_id)
  VALUES (gen_random_uuid(), 'void_pending', 'card_auth', 'void-f', '\x00', harness.v('F_A')) $q$, 'ML004');

-- R22 + R5: expiry, with time moved by the owner
SELECT harness.keep('HX', harness.move('card_auth', 'pending', 'cust:B:AED', 'settlement:cards:AED', 700,
  jsonb_build_object('expires_at', now() + interval '1 hour')));
SELECT harness.check('R22 the service cannot move the clock', $q$
  INSERT INTO ledger.test_clock (at) VALUES (now() + interval '1 day') $q$, '42501');
RESET ROLE; SET ROLE mizan_ledger_owner;
INSERT INTO ledger.test_clock (at) VALUES (now() + interval '2 hours');
SET ROLE mizan_ledger_app;
SELECT harness.check('R5 an expired hold cannot be settled', $q$
  SELECT harness.move('card_auth','post_pending','cust:B:AED','settlement:cards:AED',700,
                      jsonb_build_object('pending_id', harness.v('HX'))) $q$, 'ML005', 'has expired');
SELECT harness.check('R5 the expiry worker voids it', $q$ SELECT harness.must(ledger.expire_holds() = 1, 'one hold expired') $q$);
SELECT harness.check('R5 expired hold is released', $q$
  SELECT harness.must(debits_pending = 100, 'only H3 still held') FROM ledger.accounts WHERE code = 'cust:B:AED' $q$);
SELECT harness.as_identity('payments', 'user:ops1');   -- expire_holds set its own identity locally
RESET ROLE; SET ROLE mizan_ledger_owner;
DELETE FROM ledger.test_clock;
SET ROLE mizan_ledger_app;

-- ---------------------------------------------------------------------------
-- R6 currencies, R7 hot accounts, R8 idempotency
-- ---------------------------------------------------------------------------
SELECT harness.check('R6 USD entry on an AED account', $q$ SELECT harness.post('payment_in','posted','[
  {"acc":"settlement:aani:AED","side":"debit","amt":100},{"acc":"cust:A:AED","side":"credit","amt":100,"cur":"USD"}]') $q$,
  '23503', 'entries_account_id_currency_fkey');
SELECT harness.check('R7 hot account with a limit', $q$
  INSERT INTO ledger.accounts (id, code, type, account_class, currency, is_hot, balance_limit)
  VALUES (gen_random_uuid(), 'x:hot', 'revenue', 'income', 'AED', true, 'credits_within_debits') $q$,
  '23514', 'hot_accounts_have_no_limit');
SELECT harness.check('R8 first use of a key', $q$
  SELECT harness.move('payment_in','posted','settlement:aani:AED','cust:A:AED',10, '{"key":"k-dup"}') $q$);
SELECT harness.check('R8 same key, same service', $q$
  SELECT harness.move('payment_in','posted','settlement:aani:AED','cust:A:AED',10, '{"key":"k-dup"}') $q$,
  '23505', 'idempotency_per_service');
SELECT harness.as_identity('product', 'system:profit-accrual');
SELECT harness.check('R8 same key, another service', $q$
  SELECT harness.move('profit_accrual','posted','expense:profit:AED','cust:A:AED',10, '{"key":"k-dup"}') $q$);
SELECT harness.as_identity('payments', 'user:ops1');

-- ---------------------------------------------------------------------------
-- Reversals
-- ---------------------------------------------------------------------------
SELECT harness.keep('P', harness.move('payment_in', 'posted', 'settlement:aani:AED', 'cust:B:AED', 1000));
SELECT harness.check('reverse a pending transfer', $q$
  SELECT harness.move('payment_return','posted','cust:B:AED','settlement:aani:AED',100,
                      jsonb_build_object('reverses_id', harness.v('H3'))) $q$, 'ML006', 'only posted money');
SELECT harness.check('reverse a payment', $q$ SELECT harness.keep('RP',
  harness.move('payment_return','posted','cust:B:AED','settlement:aani:AED',1000,
               jsonb_build_object('reverses_id', harness.v('P')))) $q$);
SELECT harness.check('reverse the same payment twice', $q$
  SELECT harness.move('payment_return','posted','cust:B:AED','settlement:aani:AED',1000,
                      jsonb_build_object('reverses_id', harness.v('P'))) $q$, '23505', 'transactions_reverses_id_key');
SELECT harness.check('reverse a reversal', $q$
  SELECT harness.move('payment_return','posted','settlement:aani:AED','cust:B:AED',1000,
                      jsonb_build_object('reverses_id', harness.v('RP'))) $q$);

-- ---------------------------------------------------------------------------
-- R2, R10, R21 what the service cannot do
-- ---------------------------------------------------------------------------
SELECT harness.check('R2 service UPDATEs an entry', $q$ UPDATE ledger.entries SET amount = 1 $q$, '42501');
SELECT harness.check('R2 service DELETEs a transaction', $q$ DELETE FROM ledger.transactions $q$, '42501');
SELECT harness.check('R3 service writes a balance', $q$ UPDATE ledger.accounts SET credits_posted = 1 $q$, '42501');
SELECT harness.check('R3 service opens an account with a balance', $q$
  INSERT INTO ledger.accounts (id, code, type, account_class, currency, customer_id, credits_posted)
  VALUES (gen_random_uuid(), 'x:rich', 'liability', 'customer', 'AED', gen_random_uuid(), 1000000) $q$, '42501');
SELECT harness.check('R13 service opens an account already frozen', $q$
  INSERT INTO ledger.accounts (id, code, type, account_class, currency, customer_id, status)
  VALUES (gen_random_uuid(), 'x:st', 'liability', 'customer', 'AED', gen_random_uuid(), 'frozen') $q$, '42501');
SELECT harness.check('R10 service sets created_xid', $q$
  INSERT INTO ledger.transactions (id, kind, code, idempotency_key, request_hash, created_xid)
  VALUES (gen_random_uuid(), 'posted', 'transfer', 'xid', '\x00', '1') $q$, '42501');
SELECT harness.check('R10 service backdates effective_date', $q$
  INSERT INTO ledger.transactions (id, kind, code, idempotency_key, request_hash, effective_date)
  VALUES (gen_random_uuid(), 'posted', 'transfer', 'bd', '\x00', '2020-01-01') $q$, '42501');
SELECT harness.check('R11 service sets initiated_actor', $q$
  INSERT INTO ledger.transactions (id, kind, code, idempotency_key, request_hash, initiated_actor)
  VALUES (gen_random_uuid(), 'posted', 'transfer', 'act', '\x00', 'user:someone') $q$, '42501');
SELECT harness.check('R21 service calls the balance function', $q$
  SELECT ledger.apply_to_account(harness.acc('cust:A:AED'), 'credit', 1, false) $q$, '42501');
SELECT harness.check('R21 service applies an account change directly', $q$
  SELECT ledger.apply_account_change(r) FROM ledger.account_change_requests r LIMIT 1 $q$, '42501');
SELECT harness.check('R17 service writes the audit log directly', $q$
  INSERT INTO ledger.audit_log (seq, service, actor, action, subject, hash)
  VALUES (999, 'x', 'user:x', 'a.b', 'x', '\x00') $q$, '42501');
SELECT harness.check('R24 service runs verify_ledger', $q$ SELECT * FROM ledger.verify_ledger() $q$, '42501');
SELECT harness.check('R19 counterparty name instead of an id', $q$
  SELECT harness.move('payment_in','posted','settlement:aani:AED','cust:A:AED',10,'{"counterparty_ref":"Omar Khan"}') $q$,
  '23514', 'counterparty_ref_is_masked');
SELECT harness.check('R19 masked IBAN as counterparty', $q$
  SELECT harness.move('payment_in','posted','settlement:aani:AED','cust:A:AED',10,
                      '{"counterparty_ref":"AE07********1234","external_ref":"E2E-0001","description":"From Omar"}') $q$);

-- ---------------------------------------------------------------------------
-- R11, R12 identity and authorisation
-- ---------------------------------------------------------------------------
SELECT harness.as_identity('', 'user:ops1');
SELECT harness.check('R11 no calling service', $q$
  SELECT harness.move('transfer','posted','cust:A:AED','cust:B:AED',10) $q$, 'ML017');
SELECT harness.as_identity('payments', 'hassan');
SELECT harness.check('R11 actor without a type', $q$
  SELECT harness.move('transfer','posted','cust:A:AED','cust:B:AED',10) $q$, 'ML017');
SELECT harness.as_identity('product', 'system:profit-accrual');
SELECT harness.check('R12 product engine posts a transfer', $q$
  SELECT harness.move('transfer','posted','cust:A:AED','cust:B:AED',10) $q$, 'ML010', 'may not post');
SELECT harness.check('R12 profit paid from a settlement account', $q$
  SELECT harness.move('profit_accrual','posted','settlement:aani:AED','cust:A:AED',10) $q$, 'ML011', 'settlement');
SELECT harness.as_identity('payments', 'user:ops1');
SELECT harness.check('R12 transfer as a hold', $q$
  SELECT harness.move('transfer','pending','cust:A:AED','cust:B:AED',10) $q$, 'ML010', 'does not allow kind');
SELECT harness.check('R11 who posted is recorded', $q$
  SELECT harness.must(initiated_service = 'payments' AND initiated_actor = 'user:ops1', 'identity')
  FROM ledger.transactions WHERE id = harness.v('P') $q$);

-- ---------------------------------------------------------------------------
-- R13 account status, R14 maker-checker
-- ---------------------------------------------------------------------------
SELECT harness.keep('HC', harness.move('card_auth', 'pending', 'cust:C:AED', 'settlement:cards:AED', 1000));
SELECT harness.as_identity('customers', 'system:kyc-expiry');
SELECT harness.check('R14 KYC expiry blocks debits at once', $q$
  SELECT ledger.request_account_change(harness.acc('cust:C:AED'), 'debit_blocked', 'kyc_expired') $q$);
SELECT harness.as_identity('payments', 'user:ops1');
SELECT harness.check('R13 debit from a debit-blocked account', $q$
  SELECT harness.move('transfer','posted','cust:C:AED','cust:A:AED',100) $q$, 'ML009', 'debit_blocked');
SELECT harness.check('R13 credit to a debit-blocked account', $q$
  SELECT harness.move('transfer','posted','cust:A:AED','cust:C:AED',100) $q$);
SELECT harness.check('R13 settle a hold made before the block', $q$
  SELECT harness.move('card_auth','post_pending','cust:C:AED','settlement:cards:AED',1000,
                      jsonb_build_object('pending_id', harness.v('HC'))) $q$);
SELECT harness.as_identity('customers', 'system:kyc-renewal');
SELECT harness.check('R14 customers service lifts its own KYC block', $q$
  SELECT ledger.request_account_change(harness.acc('cust:C:AED'), 'active', 'none') $q$);
SELECT harness.check('R14 KYC block lifted without a second person', $q$
  SELECT harness.must(status = 'active', 'C active') FROM ledger.accounts WHERE code = 'cust:C:AED' $q$);

SELECT harness.as_identity('payments', 'user:ops1');
SELECT harness.keep('HF', harness.move('card_auth', 'pending', 'cust:F:AED', 'settlement:cards:AED', 1000));
SELECT harness.keep('HF2', harness.move('card_auth', 'pending', 'cust:F:AED', 'settlement:cards:AED', 500));
SELECT harness.as_identity('customers', 'system:sanctions-screening');
SELECT harness.check('R13 sanctions match freezes at once', $q$
  SELECT ledger.request_account_change(harness.acc('cust:F:AED'), 'frozen', 'sanctions') $q$);
SELECT harness.as_identity('payments', 'user:ops1');
SELECT harness.check('R13 debit from a frozen account', $q$
  SELECT harness.move('transfer','posted','cust:F:AED','cust:A:AED',100) $q$, 'ML009', 'frozen');
SELECT harness.check('R13 credit to a frozen account', $q$
  SELECT harness.move('transfer','posted','cust:A:AED','cust:F:AED',100) $q$);
SELECT harness.check('R13 settle a hold on a frozen account', $q$
  SELECT harness.move('card_auth','post_pending','cust:F:AED','settlement:cards:AED',1000,
                      jsonb_build_object('pending_id', harness.v('HF'))) $q$, 'ML009', 'frozen');
SELECT harness.check('R13 release a hold on a frozen account', $q$
  INSERT INTO ledger.transactions (id, kind, code, idempotency_key, request_hash, pending_id)
  VALUES (gen_random_uuid(), 'void_pending', 'card_auth', 'void-hf2', '\x00', harness.v('HF2')) $q$);

SELECT harness.as_identity('customers', 'system:kyc-renewal');
SELECT harness.check('R14 customers service asks to lift a sanctions freeze', $q$
  SELECT harness.keep('REQ_F', ledger.request_account_change(harness.acc('cust:F:AED'), 'active', 'none')) $q$);
SELECT harness.check('R14 the freeze stays until approved', $q$
  SELECT harness.must(status = 'frozen', 'F still frozen') FROM ledger.accounts WHERE code = 'cust:F:AED' $q$);
SELECT harness.check('R14 a system cannot approve', $q$
  SELECT ledger.approve_account_change(harness.v('REQ_F')) $q$, 'ML013');
SELECT harness.as_identity('ops', 'user:compliance1');
SELECT harness.check('R14 request an unfreeze', $q$
  SELECT harness.keep('REQ_F2', ledger.request_account_change(harness.acc('cust:F:AED'), 'active', 'none')) $q$);
SELECT harness.check('R14 approve your own request', $q$
  SELECT ledger.approve_account_change(harness.v('REQ_F2')) $q$, 'ML013');
SELECT harness.as_identity('ops', 'user:compliance2');
SELECT harness.check('R14 a second person approves', $q$ SELECT ledger.approve_account_change(harness.v('REQ_F2')) $q$);
SELECT harness.check('R14 the account is active again', $q$
  SELECT harness.must(status = 'active', 'F active') FROM ledger.accounts WHERE code = 'cust:F:AED' $q$);
SELECT harness.check('R14 approve the same request twice', $q$
  SELECT ledger.approve_account_change(harness.v('REQ_F2')) $q$, '23505', 'account_change_approvals_pkey');
SELECT harness.check('R14 a limit change waits for approval', $q$
  SELECT harness.keep('REQ_LIM', ledger.request_account_change(harness.acc('cust:G:AED'), p_overdraft_limit => 5000)) $q$);
SELECT harness.check('R14 limit unchanged before approval', $q$
  SELECT harness.must(overdraft_limit = 0, 'G limit') FROM ledger.accounts WHERE code = 'cust:G:AED' $q$);
SELECT harness.check('R7 freeze a hot account', $q$
  SELECT ledger.request_account_change(harness.acc('income:fees:AED'), 'frozen', 'bank_decision') $q$,
  '23514', 'hot_accounts_stay_active');

SELECT harness.as_identity('ops', 'user:ops1');
SELECT harness.check('R13 request to close an account with money', $q$
  SELECT harness.keep('REQ_CA', ledger.request_account_change(harness.acc('cust:A:AED'), 'closed', 'customer_request')) $q$);
SELECT harness.check('R13 request to close an empty account', $q$
  SELECT harness.keep('REQ_CZ', ledger.request_account_change(harness.acc('cust:Z:AED'), 'closed', 'customer_request')) $q$);
SELECT harness.as_identity('ops', 'user:ops2');
SELECT harness.check('R13 closing an account with money', $q$
  SELECT ledger.approve_account_change(harness.v('REQ_CA')) $q$, '23514', 'closed_accounts_are_empty');
SELECT harness.check('R13 closing an empty account', $q$ SELECT ledger.approve_account_change(harness.v('REQ_CZ')) $q$);
SELECT harness.as_identity('payments', 'user:ops1');
SELECT harness.check('R13 credit to a closed account', $q$
  SELECT harness.move('transfer','posted','cust:A:AED','cust:Z:AED',100) $q$, 'ML009', 'closed');

-- ---------------------------------------------------------------------------
-- R15 business days, R16 seals, R17 audit, R20 outbox
-- ---------------------------------------------------------------------------
SELECT harness.as_identity('ledger', 'system:eod');
SELECT harness.check('R15 close the business day', $q$ SELECT ledger.close_business_day() $q$);
SELECT harness.as_identity('payments', 'user:ops1');
SELECT harness.keep('AFTER_CLOSE', harness.move('payment_in','posted','settlement:aani:AED','cust:A:AED',10));
SELECT harness.check('R15 postings go to the next day', $q$
  SELECT harness.must(t.effective_date = (SELECT max(business_date) FROM ledger.day_seals) + 1, 'next day')
  FROM ledger.transactions t WHERE t.id = harness.v('AFTER_CLOSE') $q$);
SELECT harness.check('R16 the closed day is sealed', $q$
  SELECT harness.must(count(*) = 1 AND min(entries) > 0, 'one seal') FROM ledger.day_seals $q$);
SELECT harness.check('R17 actions are in the audit log', $q$
  SELECT harness.must(count(*) FILTER (WHERE action = 'account.changed') >= 4
                  AND count(*) FILTER (WHERE action = 'business_day.closed') = 1
                  AND count(*) FILTER (WHERE action = 'account.opened') >= 12, 'audit rows')
  FROM ledger.audit_log $q$);
-- R20 since migration 00006: the shared outbox (internal/platform/outbox).
SELECT harness.check('R20 write an event through outbox_write', $q$
  SELECT harness.must(ledger.outbox_write('00000000-0000-4000-8000-000000000001', 'ledger.events.v1',
      'transaction', harness.v('P')::text, 'transaction.posted', 1,
      'type.googleapis.com/mizan.events.v1.TransactionPosted', '\x0a01'::bytea, '00-abc-def-01') = 1, 'sequence 1') $q$);
SELECT harness.check('R20 the next event of the aggregate is sequence 2', $q$
  SELECT harness.must(ledger.outbox_write('00000000-0000-4000-8000-000000000002', 'ledger.events.v1',
      'transaction', harness.v('P')::text, 'transaction.posted', 1,
      'type.googleapis.com/mizan.events.v1.TransactionPosted', '\x0a01'::bytea) = 2, 'sequence 2') $q$);
SELECT harness.check('R20 the app role cannot insert outbox rows directly', $q$
  INSERT INTO ledger.outbox (event_id, topic, aggregate_type, aggregate_id, sequence, event_type,
    schema_version, producer, occurred_at, payload_type, payload)
  VALUES (gen_random_uuid(), 'ledger.events.v1', 'transaction', 'x', 9, 'transaction.posted', 1,
    'payments', now(), 'x', '\x00') $q$, '42501');
SELECT harness.check('R20 the app role cannot read the outbox', $q$
  SELECT count(*) FROM ledger.outbox $q$, '42501');
RESET ROLE;   -- the guards hold even for the superuser
SELECT harness.check('R20 delete an unpublished event', $q$
  DELETE FROM ledger.outbox WHERE event_id = '00000000-0000-4000-8000-000000000001' $q$, 'MO002');
SET ROLE mizan_ledger_publisher;
SELECT harness.check('R20 the publisher marks an event published', $q$
  WITH p AS (UPDATE ledger.outbox SET published_at = now()
             WHERE event_id = '00000000-0000-4000-8000-000000000001' RETURNING 1)
  SELECT harness.must(count(*) = 1, 'one row marked') FROM p $q$);
SELECT harness.check('R20 a published event cannot change', $q$
  UPDATE ledger.outbox SET published_at = now()
  WHERE event_id = '00000000-0000-4000-8000-000000000001' $q$, 'MO001');
RESET ROLE;
SELECT harness.check('R20 delete a published event (reaping)', $q$
  DELETE FROM ledger.outbox WHERE event_id = '00000000-0000-4000-8000-000000000001' $q$);
SET ROLE mizan_ledger_app;

-- ---------------------------------------------------------------------------
-- 00003: closing a named day (R15), cancelling and expiring account-change
-- requests (R13, R14)
-- ---------------------------------------------------------------------------
SELECT harness.as_identity('eod', 'system:eod');
SELECT harness.check('R15 close a day after the open one', $q$
  SELECT ledger.close_business_date((SELECT business_date FROM ledger.business_days WHERE status = 'open') + 1) $q$,
  'ML018', 'is not open');
SELECT harness.check('R15 close a day never opened', $q$
  SELECT ledger.close_business_date('2000-01-01') $q$, 'ML019', 'never opened');
SELECT harness.check('R15 close without a date', $q$ SELECT ledger.close_business_date(NULL) $q$, 'ML019');
SELECT harness.check('R15 close a closed day: nothing happens', $q$
  SELECT harness.must(NOT ledger.close_business_date((SELECT max(business_date) FROM ledger.day_seals))
                  AND (SELECT count(*) FROM ledger.business_days WHERE status = 'closed') = 1, 'idempotent') $q$);
SELECT harness.check('R15 close the open day by its date', $q$
  SELECT harness.must(ledger.close_business_date((SELECT business_date FROM ledger.business_days WHERE status = 'open')),
                      'closed by this call') $q$);
SELECT harness.check('R15 it closed that day and opened the next', $q$
  SELECT harness.must((SELECT count(*) FROM ledger.day_seals) = 2
                  AND (SELECT count(*) FROM ledger.business_days WHERE status = 'open'
                       AND business_date = (SELECT max(business_date) FROM ledger.day_seals) + 1) = 1, 'closed one') $q$);
SELECT harness.as_identity('', 'system:eod');
SELECT harness.check('R15 close by date without identity', $q$
  SELECT ledger.close_business_date((SELECT business_date FROM ledger.business_days WHERE status = 'open')) $q$, 'ML017');

SELECT harness.as_identity('customers', 'system:sanctions-screening');
INSERT INTO ledger.accounts (id, code, type, account_class, currency, customer_id, balance_limit) VALUES
  (gen_random_uuid(), 'cust:X:AED', 'liability', 'customer', 'AED', gen_random_uuid(), 'debits_within_credits');
SELECT harness.keep('FRZ_X', ledger.request_account_change(harness.acc('cust:X:AED'), 'frozen', 'sanctions'));
SELECT harness.as_identity('customers', 'user:analyst1');
SELECT harness.keep('LIFT_X1', ledger.request_account_change(harness.acc('cust:X:AED'), 'active', 'none'));
SELECT harness.keep('LIFT_X2', ledger.request_account_change(harness.acc('cust:X:AED'), 'active', 'none'));
SELECT harness.keep('LIFT_X3', ledger.request_account_change(harness.acc('cust:X:AED'), 'active', 'none'));
SELECT harness.check('R14 a request expires in seven days by default', $q$
  SELECT harness.must(expires_at BETWEEN ledger.clock_now() + interval '7 days' - interval '1 minute'
                                     AND ledger.clock_now() + interval '7 days', 'expires_at')
  FROM ledger.account_change_requests WHERE id = harness.v('LIFT_X1') $q$);
SELECT harness.as_identity('payments', 'user:ops1');
SELECT harness.check('R14 another service cancels a request', $q$
  SELECT ledger.cancel_account_change(harness.v('LIFT_X1'), 'not mine') $q$, 'ML022', 'may cancel');
SELECT harness.as_identity('customers', 'system:screening');
SELECT harness.check('R14 the requesting service cancels', $q$
  SELECT harness.must(ledger.cancel_account_change(harness.v('LIFT_X1'), 'lift rejected'), 'cancelled') $q$);
SELECT harness.check('R14 cancelling again writes nothing', $q$
  SELECT harness.must(NOT ledger.cancel_account_change(harness.v('LIFT_X1'), 'again')
                  AND (SELECT reason FROM ledger.account_change_cancellations
                       WHERE request_id = harness.v('LIFT_X1')) = 'lift rejected', 'idempotent') $q$);
SELECT harness.check('R14 cancel a change that needed no approval', $q$
  SELECT ledger.cancel_account_change(harness.v('FRZ_X'), 'x') $q$, 'ML015', 'needs no approval');
SELECT harness.check('R14 cancel without a reason', $q$
  SELECT ledger.cancel_account_change(harness.v('LIFT_X2'), '') $q$, '23514', 'account_change_cancellations_reason_check');
SELECT harness.check('R14 the app role inserts a cancellation itself', $q$
  INSERT INTO ledger.account_change_cancellations (request_id, cancelled_service, cancelled_by, reason)
  VALUES (harness.v('LIFT_X2'), 'customers', 'user:x', 'x') $q$, '42501');
SELECT harness.as_identity('customers', 'user:checker1');
SELECT harness.check('R14 approve a cancelled request', $q$
  SELECT ledger.approve_account_change(harness.v('LIFT_X1')) $q$, 'ML020', 'cancelled');
SELECT harness.check('R14 a second person approves a live request', $q$
  SELECT ledger.approve_account_change(harness.v('LIFT_X3')) $q$);
SELECT harness.as_identity('customers', 'user:analyst1');
SELECT harness.check('R14 cancel an approved request', $q$
  SELECT ledger.cancel_account_change(harness.v('LIFT_X3'), 'too late') $q$, 'ML023', 'already approved');
-- Re-freeze, then let LIFT_X2 expire.
SELECT harness.as_identity('customers', 'system:sanctions-screening');
SELECT ledger.request_account_change(harness.acc('cust:X:AED'), 'frozen', 'sanctions');
RESET ROLE; SET ROLE mizan_ledger_owner;
INSERT INTO ledger.test_clock (at) VALUES (now() + interval '7 days 1 minute');
SET ROLE mizan_ledger_app;
SELECT harness.as_identity('customers', 'user:checker1');
SELECT harness.check('R14 approve an expired request', $q$
  SELECT ledger.approve_account_change(harness.v('LIFT_X2')) $q$, 'ML021', 'expired');
SELECT harness.check('R14 a second approval after expiry is still a duplicate', $q$
  SELECT ledger.approve_account_change(harness.v('LIFT_X3')) $q$, '23505', 'account_change_approvals_pkey');
SELECT harness.check('R14 the account stays frozen', $q$
  SELECT harness.must(status = 'frozen', 'X frozen') FROM ledger.accounts WHERE code = 'cust:X:AED' $q$);
RESET ROLE; SET ROLE mizan_ledger_owner;
DELETE FROM ledger.test_clock;
SELECT harness.as_identity('customers', 'user:owner');
SELECT harness.check('R14 owner inserts an approval of a cancelled request', $q$
  INSERT INTO ledger.account_change_approvals (request_id, approved_service, approved_by)
  VALUES (harness.v('LIFT_X1'), 'customers', 'user:x') $q$, 'ML020');
SELECT harness.check('R2 owner deletes a cancellation', $q$ DELETE FROM ledger.account_change_cancellations $q$, 'ML014');
SELECT harness.check('R2 owner truncates cancellations', $q$ TRUNCATE ledger.account_change_cancellations $q$, 'ML014');
SELECT harness.check('R17 cancellations are audited', $q$
  SELECT harness.must(count(*) = 1, 'one cancel row') FROM ledger.audit_log WHERE action = 'account.change_cancelled' $q$);
RESET ROLE; SET ROLE mizan_ledger_app;
SELECT harness.as_identity('payments', 'user:ops1');

-- ---------------------------------------------------------------------------
-- R21 other roles
-- ---------------------------------------------------------------------------
RESET ROLE; SET ROLE mizan_ledger_reader;
SELECT harness.check('R21 reporting role inserts', $q$
  INSERT INTO ledger.accounts (id, code, type, account_class, currency)
  VALUES (gen_random_uuid(), 'x', 'asset', 'settlement', 'AED') $q$, '42501');
SELECT harness.check('R21 reporting role reads balances', $q$ SELECT count(*) FROM ledger.account_balances $q$);
RESET ROLE; SET ROLE mizan_ledger_owner;
SELECT harness.check('R2 owner UPDATEs an entry', $q$ UPDATE ledger.entries SET amount = 1 $q$, 'ML014', 'append-only');
SELECT harness.check('R2 owner DELETEs a transaction', $q$ DELETE FROM ledger.transactions $q$, 'ML014', 'append-only');
SELECT harness.check('R2 owner TRUNCATEs entries', $q$ TRUNCATE ledger.entries $q$, 'ML014', 'append-only');
SELECT harness.check('R2 owner edits the audit log', $q$ UPDATE ledger.audit_log SET actor = 'user:x' $q$, 'ML014');
SELECT harness.check('R2 owner deletes a seal', $q$ DELETE FROM ledger.day_seals $q$, 'ML014');
SELECT harness.check('R2 owner deletes an approval', $q$ DELETE FROM ledger.account_change_approvals $q$, 'ML014');

-- ---------------------------------------------------------------------------
-- R24 verification, as the auditor
-- ---------------------------------------------------------------------------
RESET ROLE; SET ROLE mizan_ledger_auditor;
SELECT harness.check('R24 verify_ledger finds nothing', $q$
  SELECT harness.must(count(*) = 0, string_agg(problem || ' ' || subject, '; ')) FROM ledger.verify_ledger() $q$);
RESET ROLE; SET ROLE mizan_ledger_app;
SELECT harness.check('R7 apply hot-account deltas', $q$ SELECT harness.must(ledger.apply_balance_deltas() = 1, 'fee account') $q$);
RESET ROLE; SET ROLE mizan_ledger_auditor;
SELECT harness.check('R24 verify_ledger after applying deltas', $q$
  SELECT harness.must(count(*) = 0, string_agg(problem || ' ' || subject, '; ')) FROM ledger.verify_ledger() $q$);
SELECT harness.check('R3 hand-checked balances', $q$
  SELECT harness.must(
    (SELECT posted_balance FROM ledger.account_balances WHERE code = 'cust:A:AED') = 100000 - 1200 - 90000 + 10 + 10 + 10 - 100 - 100 + 10
    AND (SELECT posted_balance FROM ledger.account_balances WHERE code = 'income:fees:AED') = 200
    AND (SELECT sum(CASE side WHEN 'debit' THEN amount ELSE -amount END) FROM ledger.entries) = 0,
    'balances') $q$);

-- Corruption must be found. Superuser bypasses the append-only triggers here
-- (session_replication_role), exactly what an insider with owner rights could do.
RESET ROLE;
SET session_replication_role = replica;
UPDATE ledger.entries SET amount = amount + 1
WHERE id = (SELECT min(id) FROM ledger.entries WHERE effective_date = (SELECT min(business_date) FROM ledger.day_seals));
UPDATE ledger.audit_log SET details = '{"tampered":true}' WHERE seq = 3;
SET session_replication_role = origin;
SET ROLE mizan_ledger_auditor;
SELECT harness.check('R16 tampering with a sealed day is detected', $q$
  SELECT harness.must(bool_or(problem = 'sealed day has changed') AND bool_or(problem = 'unbalanced transaction')
                  AND bool_or(problem = 'balance does not match entries'), string_agg(problem, '; '))
  FROM ledger.verify_ledger() $q$);
SELECT harness.check('R16 tampering with the audit log is detected', $q$
  SELECT harness.must(bool_or(problem = 'audit log chain broken'), 'audit') FROM ledger.verify_ledger() $q$);
RESET ROLE;
SET session_replication_role = replica;
UPDATE ledger.entries SET amount = amount - 1
WHERE id = (SELECT min(id) FROM ledger.entries WHERE effective_date = (SELECT min(business_date) FROM ledger.day_seals));
SET session_replication_role = origin;
-- (the audit row stays tampered: its chain cannot be repaired without the original)

-- ---------------------------------------------------------------------------
-- Codes for cards, products and payments suspense (migration 00004)
-- ---------------------------------------------------------------------------
SELECT harness.check('codes 00004 exist with the right services', $q$
  SELECT harness.must((SELECT count(*) FROM ledger.txn_codes WHERE
      (code = 'card_capture' AND allowed_services = '{cards}' AND allowed_kinds = '{posted}'
         AND allowed_classes = '{customer,settlement,suspense}')
   OR (code IN ('wakala_closure', 'murabaha_early_settlement') AND allowed_services = '{product}'
         AND allowed_kinds = '{posted}' AND allowed_classes = '{customer}')
   OR (code = 'payment_suspense' AND allowed_services = '{payments}' AND allowed_kinds = '{posted}'
         AND allowed_classes = '{customer,settlement,suspense}')) = 4, 'four new codes') $q$);
SELECT harness.check('cards may post the card codes, payments keeps them', $q$
  SELECT harness.must((SELECT count(*) FROM ledger.txn_codes WHERE code IN ('card_auth','card_refund','chargeback')
      AND allowed_services @> '{payments,cards}') = 3, 'card codes') $q$);
SELECT harness.check('cards cannot use payment codes', $q$
  SELECT harness.must(NOT EXISTS (SELECT 1 FROM ledger.txn_codes WHERE 'cards' = ANY (allowed_services)
      AND code IN ('transfer','payment_out','payment_in','payment_return','payment_suspense')), 'cards on payment code') $q$);
SELECT harness.as_identity('cards', 'user:ops1');
SELECT harness.check('R9 cards posting a payment code is refused', $q$
  SELECT harness.move('payment_in','posted','cust:A:AED','cust:B:AED',100) $q$, 'ML010', 'may not post code');
SELECT harness.as_identity('payments', 'user:ops1');

-- ---------------------------------------------------------------------------
-- Reconciliation suspense (migration 00005)
-- ---------------------------------------------------------------------------
SELECT harness.check('code 00005 recon_suspense is recon''s only code', $q$
  SELECT harness.must((SELECT count(*) FROM ledger.txn_codes WHERE code = 'recon_suspense' AND allowed_services = '{recon}'
      AND allowed_kinds = '{posted}' AND allowed_classes = '{settlement,suspense}') = 1
    AND (SELECT count(*) FROM ledger.txn_codes WHERE 'recon' = ANY (allowed_services)) = 1, 'recon_suspense') $q$);
SELECT harness.check('00005 opens suspense:recon:AED, a liability suspense account', $q$
  SELECT harness.must(EXISTS (SELECT 1 FROM ledger.accounts WHERE code = 'suspense:recon:AED' AND type = 'liability'
      AND account_class = 'suspense' AND currency = 'AED' AND NOT is_hot AND balance_limit = 'none'), 'account') $q$);
SELECT harness.as_identity('recon', 'user:ops1');
SELECT harness.check('recon posts a break to suspense', $q$
  SELECT harness.move('recon_suspense','posted','settlement:aani:AED','suspense:recon:AED',3300) $q$);
SELECT harness.check('R12 recon_suspense may not touch a customer account', $q$
  SELECT harness.move('recon_suspense','posted','settlement:aani:AED','cust:A:AED',100) $q$, 'ML011', 'may not touch');
SELECT harness.check('R9 recon posting a payment code is refused', $q$
  SELECT harness.move('payment_in','posted','settlement:aani:AED','suspense:recon:AED',100) $q$, 'ML010', 'may not post code');
SELECT harness.check('recon_suspense is posted only, never a hold', $q$
  SELECT harness.move('recon_suspense','pending','settlement:aani:AED','suspense:recon:AED',100) $q$, 'ML010', 'does not allow kind');
SELECT harness.as_identity('payments', 'user:ops1');
SELECT harness.check('R9 payments posting recon_suspense is refused', $q$
  SELECT harness.move('recon_suspense','posted','settlement:aani:AED','suspense:recon:AED',100) $q$, 'ML010', 'may not post code');

-- ---------------------------------------------------------------------------
-- Report
-- ---------------------------------------------------------------------------
SELECT format('%s  %-52s %s', CASE WHEN pass THEN 'PASS' ELSE 'FAIL' END, name,
              CASE WHEN pass THEN got ELSE 'expected ' || expected || ', got ' || got END)
FROM harness.results ORDER BY id;
SELECT format('%s checks, %s passed, %s failed', count(*), count(*) FILTER (WHERE pass),
              count(*) FILTER (WHERE NOT pass)) FROM harness.results;
DO $$ BEGIN
  IF EXISTS (SELECT 1 FROM harness.results WHERE NOT pass) THEN RAISE EXCEPTION 'rule tests failed'; END IF;
END $$;
