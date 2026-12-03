-- Raise stock on databases seeded before the inventory increase (the seed in
-- schema.sql only inserts missing products). New databases already start at
-- 50,000, so this is a no-op there. FT-001 stays deliberately scarce.
UPDATE products SET stock = GREATEST(stock, 50000) WHERE sku <> 'FT-001';
