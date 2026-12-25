SELECT
    product,
    count(*) AS orders,
    sum(amount_cents) AS revenue_cents
FROM orders
WHERE status = 'paid'
  AND created_at >= %(start)s
  AND created_at < %(end)s
GROUP BY product
ORDER BY revenue_cents DESC, product
LIMIT 5
