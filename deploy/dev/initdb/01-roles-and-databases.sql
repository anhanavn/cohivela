-- Local development only. Runs once, as the Compose bootstrap superuser, when
-- the data volume is empty (`make db-reset` runs it again).
-- The passwords are development-only values for this machine; never reuse them.
--
-- Roles (architecture/04-data-model.md §4.10):
--   cohivela_owner  owns both databases and their schema; `cohivela migrate` connects as it
--   cohivela_app    every other command; migrations grant it SELECT, INSERT and column-level UPDATE
-- Roles are cluster-level objects, so migrations cannot create them; they only grant to them.

CREATE ROLE cohivela_owner LOGIN PASSWORD 'cohivela_owner_dev';
CREATE ROLE cohivela_app   LOGIN PASSWORD 'cohivela_app_dev';

-- The development database "cohivela" is created by the image (POSTGRES_DB).
-- Since PostgreSQL 15 its public schema belongs to the database owner, so the
-- owner role gets DDL rights there and nobody else does.
ALTER DATABASE cohivela OWNER TO cohivela_owner;

-- A separate database for automated tests, so test runs never touch "cohivela".
CREATE DATABASE cohivela_test OWNER cohivela_owner;

-- Only the two roles may connect, and nobody but the owner may create
-- temporary tables (PUBLIC has CONNECT and TEMPORARY by default).
REVOKE ALL ON DATABASE cohivela, cohivela_test FROM PUBLIC;
GRANT CONNECT ON DATABASE cohivela, cohivela_test TO cohivela_app;
