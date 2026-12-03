-- Idempotent schema + seed. Applied by the app on startup.

CREATE TABLE IF NOT EXISTS products (
    id           SERIAL PRIMARY KEY,
    sku          TEXT        NOT NULL UNIQUE,
    name         TEXT        NOT NULL,
    description  TEXT        NOT NULL DEFAULT '',
    category     TEXT        NOT NULL,
    emoji        TEXT        NOT NULL DEFAULT '🏷️',
    price_cents  INTEGER     NOT NULL CHECK (price_cents >= 0),
    stock        INTEGER     NOT NULL CHECK (stock >= 0),
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Anonymous carts, identified by a cookie holding the cart UUID.
CREATE TABLE IF NOT EXISTS carts (
    id          UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS cart_items (
    cart_id     UUID    NOT NULL REFERENCES carts(id) ON DELETE CASCADE,
    product_id  INTEGER NOT NULL REFERENCES products(id),
    quantity    INTEGER NOT NULL CHECK (quantity > 0),
    added_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (cart_id, product_id)
);

CREATE TABLE IF NOT EXISTS orders (
    id                BIGSERIAL   PRIMARY KEY,
    cart_id           UUID        REFERENCES carts(id) ON DELETE SET NULL,
    customer_name     TEXT        NOT NULL,
    email             TEXT        NOT NULL,
    shipping_address  TEXT        NOT NULL,
    total_cents       INTEGER     NOT NULL CHECK (total_cents >= 0),
    status            TEXT        NOT NULL DEFAULT 'confirmed',
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS order_items (
    id                BIGSERIAL PRIMARY KEY,
    order_id          BIGINT  NOT NULL REFERENCES orders(id) ON DELETE CASCADE,
    product_id        INTEGER NOT NULL REFERENCES products(id),
    -- Snapshot of name/price at purchase time.
    product_name      TEXT    NOT NULL,
    unit_price_cents  INTEGER NOT NULL CHECK (unit_price_cents >= 0),
    quantity          INTEGER NOT NULL CHECK (quantity > 0)
);

CREATE INDEX IF NOT EXISTS order_items_order_id_idx ON order_items (order_id);
CREATE INDEX IF NOT EXISTS orders_cart_id_idx ON orders (cart_id);

-- Runtime knobs for failure scenarios, one row. catalog_read_delay_ms makes the
-- catalog service's Postgres reads artificially slow (it runs pg_sleep in the
-- same transaction), so the effect of the Valkey cache is easy to see.
-- Change it live:  UPDATE demo_settings SET catalog_read_delay_ms = 300;
CREATE TABLE IF NOT EXISTS demo_settings (
    id                     BOOLEAN PRIMARY KEY DEFAULT true CHECK (id),
    catalog_read_delay_ms  INTEGER NOT NULL DEFAULT 0 CHECK (catalog_read_delay_ms >= 0)
);
-- OOMKill scenario (scenarios/oomkill.sh): oomkill_pod names one web app pod
-- (empty = off). That pod allocates memory steadily so it reaches its
-- container memory limit, and is OOMKilled, about oomkill_seconds after the
-- leak starts. An OOMKill restarts the container in the same pod, so the name
-- still matches and it leaks again until the pod is in CrashLoopBackOff,
-- while the other app pods keep serving. Each app pod reads the row at
-- startup and every 30 seconds.
-- Change it live:  UPDATE demo_settings SET oomkill_pod = 'sports-store-...';
ALTER TABLE demo_settings
    ADD COLUMN IF NOT EXISTS oomkill_pod      TEXT    NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS oomkill_seconds  INTEGER NOT NULL DEFAULT 30
        CHECK (oomkill_seconds > 0);
-- Slow memory leak in the catalog service (scenarios/slow-leak.sh): while
-- catalog_leak_enabled is true, every catalog pod leaks memory, slowly by
-- default: about 6 minutes from leak start to OOMKill (~20 MiB/min against
-- its 128Mi limit), so the growth shows on the dashboard and in alerts long
-- before anything fails.
ALTER TABLE demo_settings
    ADD COLUMN IF NOT EXISTS catalog_leak_enabled      BOOLEAN NOT NULL DEFAULT false,
    ADD COLUMN IF NOT EXISTS catalog_leak_oom_seconds  INTEGER NOT NULL DEFAULT 360
        CHECK (catalog_leak_oom_seconds > 0);
INSERT INTO demo_settings DEFAULT VALUES ON CONFLICT DO NOTHING;

-- Seed catalog. ON CONFLICT keeps restarts from resetting stock levels.
-- Stock is sized for the load generator (~25 req/s, ~4 units sold per
-- second spread over 17 products, so ~25k units of each per day): 50,000 lasts
-- about 2 days. The Adjustable Dumbbell stays deliberately scarce so the
-- out-of-stock path has something to exercise (the load generator skips it).
INSERT INTO products (sku, name, description, category, emoji, price_cents, stock) VALUES
    ('BB-001', 'Pro Game Basketball',      'Official size 7 composite leather ball with deep channels for grip.',      'Basketball', '🏀',  4999, 50000),
    ('BB-002', 'Breakaway Hoop Net',       'All-weather nylon net that fits standard 18" rims.',                       'Basketball', '🥅',  1499, 50000),
    ('SC-001', 'Match Soccer Ball',        'Thermo-bonded size 5 ball, FIFA quality approved.',                         'Soccer',     '⚽',  3999, 50000),
    ('SC-002', 'Speed Shin Guards',        'Lightweight shell with ankle protection and compression sleeve.',          'Soccer',     '🦵',  2499, 50000),
    ('BS-001', 'Maple Wood Bat',           '33" pro-grade maple bat with cupped end.',                                 'Baseball',   '🏏', 11999, 50000),
    ('BS-002', 'Leather Fielding Glove',   '11.5" infield glove, pre-oiled for a faster break-in.',                    'Baseball',   '🧤',  8999, 50000),
    ('BS-003', 'Practice Baseballs (12)',  'Dozen cork-center practice balls with raised seams.',                      'Baseball',   '⚾',  2999, 50000),
    ('TN-001', 'Graphite Tennis Racket',   'Mid-plus head, 300g, pre-strung at 55 lbs.',                               'Tennis',     '🎾', 15999, 50000),
    ('TN-002', 'Tennis Balls (3-pack)',    'Extra-duty felt for hard courts.',                                         'Tennis',     '🟡',   699, 50000),
    ('FB-001', 'Composite Football',       'Official size with tacky grip and double laces.',                          'Football',   '🏈',  3499, 50000),
    ('HK-001', 'Carbon Hockey Stick',      'Senior flex 85, mid-kick point for quick release.',                        'Hockey',     '🏒', 17999, 50000),
    ('HK-002', 'Hockey Pucks (6-pack)',    'Regulation 6 oz vulcanized rubber pucks.',                                 'Hockey',     '⚫',  1299, 50000),
    ('GF-001', 'Distance Golf Balls (12)', 'Two-piece construction built for maximum carry.',                          'Golf',       '⛳',  2499, 50000),
    ('RN-001', 'Trail Running Shoes',      'Rock plate, 6mm drop, aggressive lugs for loose terrain.',                 'Running',    '👟', 12999, 50000),
    ('FT-001', 'Adjustable Dumbbell',      'Dial from 5 to 52.5 lbs in 2.5 lb increments.',                            'Fitness',    '🏋️', 19999, 8),
    ('FT-002', 'Jump Rope',                'Ball-bearing speed rope with adjustable steel cable.',                     'Fitness',    '🪢',  1599, 50000),
    ('CY-001', 'Cycling Helmet',           'MIPS-equipped road helmet with 18 vents.',                                 'Cycling',    '🚴',  8999, 50000),
    ('BX-001', 'Boxing Gloves 14oz',       'Multi-layer foam padding with hook-and-loop closure.',                     'Boxing',     '🥊',  5999, 50000)
ON CONFLICT (sku) DO NOTHING;
