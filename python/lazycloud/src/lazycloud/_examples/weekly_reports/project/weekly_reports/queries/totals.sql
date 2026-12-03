SELECT
    count(*) FILTER (WHERE status = 'paid') AS orders,
    coalesce(sum(amount_cents) FILTER (WHERE status = 'paid'), 0) AS revenue_cents,
    count(DISTINCT customer_id) FILTER (WHERE status = 'paid') AS customers,
    count(*) FILTER (WHERE status = 'refunded') AS refunds
FROM orders
WHERE created_at >= %(start)s
  AND created_at < %(end)s
