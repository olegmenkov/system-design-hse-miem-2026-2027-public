-- 0031 (HW1, V3): места группы ищутся по group_id (снятие группы, истечение, проверка заказа).
-- CONCURRENTLY — без блокировки записи в holds, поэтому отдельным файлом и вне транзакции.
CREATE INDEX CONCURRENTLY IF NOT EXISTS holds_group_idx ON holds (group_id) WHERE group_id IS NOT NULL;
