-- One Postgres server locally, one database per service (ADR-007).
-- Each service's roles are created by its own NN-<service>-roles.sql here
-- (roles are cluster-wide); its schema and grants by its migrations.
CREATE DATABASE ledger;
CREATE DATABASE customers;
CREATE DATABASE payments;
CREATE DATABASE aml;
CREATE DATABASE products;
-- Nobody but the superuser connects until a service's migrations grant it.
REVOKE CONNECT ON DATABASE ledger, customers, payments, aml, products FROM PUBLIC;
