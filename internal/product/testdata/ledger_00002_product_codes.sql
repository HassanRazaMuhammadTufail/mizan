-- Proposed migrations/ledger/00002_product_codes.sql (additive). The product
-- engine's tests apply the Up section as mizan_ledger_owner on top of
-- 00001, because the ledger migrations belong to the ledger's owners and
-- are not changed from the product engine's branch. Keep the two identical.
-- Explained in docs/design/product-engine.md.

-- +goose Up
-- +goose StatementBegin
DO $$
BEGIN
  IF current_user <> 'mizan_ledger_owner' THEN
    RAISE EXCEPTION 'ledger migrations must run as mizan_ledger_owner, not %', current_user;
  END IF;
END $$;
-- +goose StatementEnd

-- Murabaha financing. Only the product service posts these, only as posted
-- transactions. late_payment_charity can touch customer and suspense
-- (charity) accounts only: the database refuses a late charge to income.
INSERT INTO ledger.txn_codes VALUES
 ('murabaha_purchase',       'Bank buys the Murabaha asset from the supplier',               '{product}', '{posted}', '{customer,settlement}'),
 ('murabaha_sale',           'Bank sells the asset to the customer at cost plus profit',     '{product}', '{posted}', '{customer}'),
 ('murabaha_instalment',     'Murabaha instalment collected from the customer',               '{product}', '{posted}', '{customer}'),
 ('murabaha_profit_release', 'Deferred Murabaha profit recognised at the effective rate',    '{product}', '{posted}', '{customer,income}'),
 ('late_payment_charity',    'Late payment charge, held for charity and never bank income',  '{product}', '{posted}', '{customer,suspense}');

-- +goose Down
DELETE FROM ledger.txn_codes WHERE code IN
  ('murabaha_purchase', 'murabaha_sale', 'murabaha_instalment', 'murabaha_profit_release', 'late_payment_charity');
