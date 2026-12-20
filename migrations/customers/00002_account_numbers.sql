-- Customers schema, second migration (task P2.5): the sequence IBAN account
-- numbers come from, and a rule of one account per customer, currency and
-- product. Explained in docs/design/customers.md ("Onboarding and KYC").
-- Target: PostgreSQL 17. Applied by goose as mizan_customers_owner.

-- +goose Up
-- +goose StatementBegin
DO $$
BEGIN
  IF current_user <> 'mizan_customers_owner' THEN
    RAISE EXCEPTION 'customers migrations must run as mizan_customers_owner, not %', current_user;
  END IF;
END $$;
-- +goose StatementEnd

SET LOCAL search_path = pg_catalog, customers;

-- The 16-digit account number of an IBAN (UAE: AE, 2 check digits, 3-digit
-- bank code, 16-digit account number). A sequence never hands a value out
-- twice, so numbers are unique without a lookup, and a number taken by a
-- transaction that rolls back is simply skipped. Starts at 10^9 so numbers
-- are not trivially short; the service pads to 16 digits.
CREATE SEQUENCE customers.account_number_seq
  AS bigint START WITH 1000000000 MINVALUE 1000000000 MAXVALUE 9999999999999999 NO CYCLE;
GRANT USAGE ON SEQUENCE customers.account_number_seq TO mizan_customers_app;

-- A customer has one account per currency and product. This is what makes
-- linking an account twice (a retried verification) a no-op rather than a
-- second IBAN for the same ledger account.
CREATE UNIQUE INDEX customer_accounts_one_per_product
  ON customers.customer_accounts (customer_id, currency, product_code);

RESET search_path;

-- +goose Down
DROP INDEX customers.customer_accounts_one_per_product;
DROP SEQUENCE customers.account_number_seq;
