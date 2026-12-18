-- Rule tests for docs/design/ledger-schema.sql. Run as a superuser on a fresh database
-- after loading the schema:  psql -d ledger -f ledger-schema.sql && psql -d ledger -f ledger-schema-tests.sql
-- Each expect_fail line must print PASS; verify_ledger() must return no rows.

\set ON_ERROR_STOP on
\pset footer off
-- helper: run SQL, expect it to fail, report
CREATE FUNCTION expect_fail(label text, stmt text) RETURNS text LANGUAGE plpgsql AS $$
BEGIN
  BEGIN
    EXECUTE stmt;
    EXECUTE 'SET CONSTRAINTS ALL IMMEDIATE';
  EXCEPTION WHEN OTHERS THEN
    RETURN 'PASS  ' || label || '  -> rejected: ' || SQLERRM;
  END;
  RAISE EXCEPTION 'FAIL  % was accepted', label;
END $$;
GRANT EXECUTE ON FUNCTION expect_fail(text,text) TO mizan_ledger_app;

-- test transfer helper, as the service would do it: lock accounts in id order first
CREATE FUNCTION t_post(p_key text, p_kind txn_kind, legs jsonb, p_pending uuid DEFAULT NULL)
RETURNS uuid LANGUAGE plpgsql AS $$
DECLARE v_id uuid := gen_random_uuid(); l jsonb;
BEGIN
  PERFORM lock_accounts(ARRAY(SELECT (x->>'acct')::uuid FROM jsonb_array_elements(legs) x));
  INSERT INTO ledger_transactions (id, kind, idempotency_key, request_hash, pending_id)
    VALUES (v_id, p_kind, p_key, '\x00', p_pending);
  FOR l IN SELECT * FROM jsonb_array_elements(legs) LOOP
    INSERT INTO ledger_entries (transaction_id, account_id, currency, side, amount)
    VALUES (v_id, (l->>'acct')::uuid, coalesce(l->>'cur','AED'), (l->>'side')::entry_side, (l->>'amt')::bigint);
  END LOOP;
  RETURN v_id;
END $$;
GRANT EXECUTE ON FUNCTION t_post(text,txn_kind,jsonb,uuid) TO mizan_ledger_app;

SET ROLE mizan_ledger_app;

INSERT INTO accounts (id, code, type, currency, balance_limit, is_hot) VALUES
 ('00000000-0000-0000-0000-000000000001','bank:cash:AED','asset','AED','none',false),
 ('00000000-0000-0000-0000-000000000002','cust:A:AED','liability','AED','debits_within_credits',false),
 ('00000000-0000-0000-0000-000000000003','cust:B:AED','liability','AED','debits_within_credits',false),
 ('00000000-0000-0000-0000-000000000004','bank:fees:AED','revenue','AED','none',true),
 ('00000000-0000-0000-0000-000000000005','bank:card-clearing:AED','liability','AED','none',false),
 ('00000000-0000-0000-0000-000000000006','cust:A:USD','liability','USD','debits_within_credits',false);

\echo '--- happy paths'
SELECT t_post('dep-1','posted','[{"acct":"00000000-0000-0000-0000-000000000001","side":"debit","amt":100000},{"acct":"00000000-0000-0000-0000-000000000002","side":"credit","amt":100000}]') AS deposit \gset
SELECT t_post('xfer-1','posted','[{"acct":"00000000-0000-0000-0000-000000000002","side":"debit","amt":30500},{"acct":"00000000-0000-0000-0000-000000000003","side":"credit","amt":30000},{"acct":"00000000-0000-0000-0000-000000000004","side":"credit","amt":500}]') AS xfer \gset
SELECT t_post('hold-1','pending','[{"acct":"00000000-0000-0000-0000-000000000002","side":"debit","amt":20000},{"acct":"00000000-0000-0000-0000-000000000005","side":"credit","amt":20000}]') AS hold1 \gset
SELECT code, posted_balance, available_balance, debits_pending FROM account_balances WHERE code='cust:A:AED';
SELECT t_post('cap-1','post_pending','[{"acct":"00000000-0000-0000-0000-000000000002","side":"debit","amt":15000},{"acct":"00000000-0000-0000-0000-000000000005","side":"credit","amt":15000}]', :'hold1') AS cap1 \gset
SELECT t_post('hold-2','pending','[{"acct":"00000000-0000-0000-0000-000000000002","side":"debit","amt":1000},{"acct":"00000000-0000-0000-0000-000000000005","side":"credit","amt":1000}]') AS hold2 \gset
INSERT INTO ledger_transactions (id, kind, idempotency_key, request_hash, pending_id) VALUES (gen_random_uuid(),'void_pending','void-2','\x00', :'hold2');
SELECT t_post('hold-3','pending','[{"acct":"00000000-0000-0000-0000-000000000002","side":"debit","amt":1000},{"acct":"00000000-0000-0000-0000-000000000005","side":"credit","amt":1000}]') AS hold3 \gset
SELECT t_post('rev-1','posted','[{"acct":"00000000-0000-0000-0000-000000000003","side":"debit","amt":100},{"acct":"00000000-0000-0000-0000-000000000002","side":"credit","amt":100}]') AS rev_src \gset

\echo '--- rules that must reject'
SELECT expect_fail('unbalanced transaction', $q$SELECT t_post('bad-1','posted','[{"acct":"00000000-0000-0000-0000-000000000001","side":"debit","amt":100},{"acct":"00000000-0000-0000-0000-000000000002","side":"credit","amt":99}]')$q$);
SELECT expect_fail('one-leg transaction', $q$SELECT t_post('bad-2','posted','[{"acct":"00000000-0000-0000-0000-000000000001","side":"debit","amt":100}]')$q$);
SELECT expect_fail('transaction with no entries', $q$INSERT INTO ledger_transactions (id,kind,idempotency_key,request_hash) VALUES (gen_random_uuid(),'posted','bad-3','\x00')$q$);
SELECT expect_fail('overdraft', $q$SELECT t_post('bad-4','posted','[{"acct":"00000000-0000-0000-0000-000000000002","side":"debit","amt":80000},{"acct":"00000000-0000-0000-0000-000000000003","side":"credit","amt":80000}]')$q$);
SELECT expect_fail('pending debit counts against funds', $q$SELECT t_post('bad-5','posted','[{"acct":"00000000-0000-0000-0000-000000000002","side":"debit","amt":54500},{"acct":"00000000-0000-0000-0000-000000000003","side":"credit","amt":54500}]')$q$);
SELECT expect_fail('posting a pending transfer twice', format($q$SELECT t_post('bad-6','post_pending','[{"acct":"00000000-0000-0000-0000-000000000002","side":"debit","amt":100},{"acct":"00000000-0000-0000-0000-000000000005","side":"credit","amt":100}]', %L)$q$, :'hold1'));
SELECT expect_fail('post larger than the hold', format($q$SELECT t_post('bad-7','post_pending','[{"acct":"00000000-0000-0000-0000-000000000002","side":"debit","amt":2000},{"acct":"00000000-0000-0000-0000-000000000005","side":"credit","amt":2000}]', %L)$q$, :'hold3'));
SELECT expect_fail('USD entry on an AED account', $q$SELECT t_post('bad-8','posted','[{"acct":"00000000-0000-0000-0000-000000000002","side":"debit","amt":10,"cur":"USD"},{"acct":"00000000-0000-0000-0000-000000000006","side":"credit","amt":10,"cur":"USD"}]')$q$);
SELECT expect_fail('adding an entry to an old transaction', format($q$INSERT INTO ledger_entries (transaction_id,account_id,currency,side,amount) VALUES (%L,'00000000-0000-0000-0000-000000000001','AED','debit',1)$q$, :'deposit'));
SELECT expect_fail('UPDATE an entry', $q$UPDATE ledger_entries SET amount = 1$q$);
SELECT expect_fail('DELETE a transaction', $q$DELETE FROM ledger_transactions$q$);
SELECT expect_fail('writing a balance directly', $q$UPDATE accounts SET credits_posted = 999999999$q$);
SELECT expect_fail('opening an account with a balance', $q$INSERT INTO accounts (id,code,type,currency,credits_posted) VALUES (gen_random_uuid(),'x','liability','AED',5000)$q$);
SELECT expect_fail('hot account with a limit', $q$INSERT INTO accounts (id,code,type,currency,balance_limit,is_hot) VALUES (gen_random_uuid(),'y','liability','AED','debits_within_credits',true)$q$);
SELECT expect_fail('reusing an idempotency key', $q$SELECT t_post('dep-1','posted','[{"acct":"00000000-0000-0000-0000-000000000001","side":"debit","amt":1},{"acct":"00000000-0000-0000-0000-000000000002","side":"credit","amt":1}]')$q$);
SELECT expect_fail('reversing a pending transfer', format($q$INSERT INTO ledger_transactions (id,kind,idempotency_key,request_hash,reverses_id) VALUES (gen_random_uuid(),'posted','bad-9','\x00',%L)$q$, :'hold3'));
SELECT expect_fail('calling the balance function directly', $q$SELECT apply_to_account('00000000-0000-0000-0000-000000000002','credit',1000,false)$q$);

\echo '--- reversal of posted money is allowed, once'
BEGIN;
INSERT INTO ledger_transactions (id,kind,idempotency_key,request_hash,reverses_id) VALUES ('00000000-0000-0000-0000-0000000000aa','posted','rev-1-undo','\x00',:'rev_src');
INSERT INTO ledger_entries (transaction_id,account_id,currency,side,amount) VALUES
 ('00000000-0000-0000-0000-0000000000aa','00000000-0000-0000-0000-000000000002','AED','debit',100),
 ('00000000-0000-0000-0000-0000000000aa','00000000-0000-0000-0000-000000000003','AED','credit',100);
COMMIT;
SELECT expect_fail('reversing the same transaction twice', format($q$INSERT INTO ledger_transactions (id,kind,idempotency_key,request_hash,reverses_id) VALUES (gen_random_uuid(),'posted','bad-10','\x00',%L)$q$, :'rev_src'));

\echo '--- balances (fees is a hot account: stored + waiting deltas)'
SELECT code, posted_balance, available_balance, debits_pending, credits_pending FROM account_balances ORDER BY code;
SELECT count(*) AS waiting_deltas FROM balance_deltas;
\echo '--- verify_ledger() before applying deltas (expect no rows)'
SELECT * FROM verify_ledger();
SELECT apply_balance_deltas() AS accounts_updated;
SELECT count(*) AS waiting_deltas FROM balance_deltas;
\echo '--- verify_ledger() after applying deltas (expect no rows)'
SELECT * FROM verify_ledger();

\echo '--- even the table owner cannot edit history (triggers, not just grants)'
RESET ROLE;
SELECT expect_fail('owner UPDATE of an entry', $q$UPDATE ledger_entries SET amount = 1$q$);
SELECT expect_fail('owner DELETE of a transaction', $q$DELETE FROM ledger_transactions$q$);
SELECT expect_fail('owner TRUNCATE of entries', $q$TRUNCATE ledger_entries CASCADE$q$);
