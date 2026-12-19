-- Demo dataset: 1,000 customers and 10,000 orders, built with INSERT ... SELECT
-- over a digits table (there is no generate_series).
CREATE TABLE digits (d INTEGER);
INSERT INTO digits VALUES (0), (1), (2), (3), (4), (5), (6), (7), (8), (9);

CREATE TABLE customers (id INTEGER PRIMARY KEY, name TEXT NOT NULL, country TEXT);
CREATE TABLE orders (
  id INTEGER PRIMARY KEY,
  customer_id INTEGER NOT NULL,
  total INTEGER,
  status TEXT DEFAULT 'open'
);
CREATE INDEX orders_customer ON orders (customer_id);

INSERT INTO customers
  SELECT a.d * 100 + b.d * 10 + c.d + 1,
         'customer-' || (a.d * 100 + b.d * 10 + c.d + 1),
         CASE c.d % 4 WHEN 0 THEN 'us' WHEN 1 THEN 'de' WHEN 2 THEN 'in' ELSE 'jp' END
  FROM digits a, digits b, digits c;

INSERT INTO orders (customer_id, total, status)
  SELECT (a.d * 397 + b.d * 41 + c.d * 7 + e.d * 13) % 1000 + 1,
         (a.d * 1000 + b.d * 100 + c.d * 10 + e.d) * 37 % 5000,
         CASE e.d % 3 WHEN 0 THEN 'paid' WHEN 1 THEN 'open' ELSE 'void' END
  FROM digits a, digits b, digits c, digits e;

ANALYZE;

SELECT COUNT(*) AS customers FROM customers;
SELECT COUNT(*) AS orders FROM orders;

-- Revenue by country: hash join + hash aggregate.
SELECT c.country, COUNT(*) AS orders, SUM(o.total) AS revenue
FROM customers c JOIN orders o ON o.customer_id = c.id
WHERE o.status = 'paid'
GROUP BY c.country
ORDER BY revenue DESC;

-- One customer's orders: rowid lookup + index nested-loop join.
EXPLAIN SELECT o.id, o.total FROM customers c JOIN orders o ON o.customer_id = c.id WHERE c.id = 42;

EXPLAIN ANALYZE
SELECT c.country, SUM(o.total) FROM orders o JOIN customers c ON o.customer_id = c.id GROUP BY c.country;

-- Customers with no voided orders: NOT EXISTS becomes an anti join.
EXPLAIN SELECT COUNT(*) FROM customers c
WHERE NOT EXISTS (SELECT 1 FROM orders o WHERE o.customer_id = c.id AND o.status = 'void');

-- Each customer's largest order: a correlated SubPlan probing orders_customer.
EXPLAIN ANALYZE
SELECT c.id, (SELECT MAX(o.total) FROM orders o WHERE o.customer_id = c.id) AS biggest
FROM customers c WHERE c.country = 'jp' ORDER BY biggest DESC LIMIT 3;

-- Countries that have big spenders or no orders at all.
SELECT country FROM customers WHERE id IN (SELECT customer_id FROM orders WHERE total > 4990)
UNION
SELECT country FROM customers c WHERE NOT EXISTS (SELECT 1 FROM orders o WHERE o.customer_id = c.id)
ORDER BY country;
