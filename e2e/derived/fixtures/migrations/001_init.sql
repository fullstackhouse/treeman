CREATE TABLE products (id integer PRIMARY KEY, name text NOT NULL);

INSERT INTO products (id, name) VALUES
  (1, 'Widget'),
  (2, 'Gadget'),
  (3, 'Doohickey');

-- migrate.sh commits this file in one transaction. The pause keeps the
-- table uncommitted long enough that a seed started alongside this
-- migrate, rather than after the whole Postgres prepare, finds no
-- `products` table and fails.
DO $$ BEGIN PERFORM pg_sleep(1); END $$;
