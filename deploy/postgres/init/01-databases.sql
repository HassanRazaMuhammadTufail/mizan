-- One Postgres server locally, one database per service (ADR-007).
-- Each service's roles are created by its own migrations, not here.
CREATE DATABASE ledger;
CREATE DATABASE customers;
CREATE DATABASE payments;
CREATE DATABASE aml;
CREATE DATABASE products;
-- Nobody but the superuser connects until a service's migrations grant it.
REVOKE CONNECT ON DATABASE ledger, customers, payments, aml, products FROM PUBLIC;
