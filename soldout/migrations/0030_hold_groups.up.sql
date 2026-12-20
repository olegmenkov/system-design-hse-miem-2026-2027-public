-- 0030 (HW1, V3 «Друзья рядом», ADR-101): группа мест рядом — N hold одного пользователя в одном ряду сектора.
-- row_no, seat_from, seat_to — снимок раскладки catalog на момент удержания (раскладка не меняется во время продаж).
-- FK на таблицы catalog нет (constitution, раздел 5). Статус группы не хранится: он выводится из статусов её hold.
CREATE TABLE hold_groups (
    id              uuid        PRIMARY KEY,
    event_id        uuid        NOT NULL,
    sector_id       uuid        NOT NULL,
    user_id         uuid        NOT NULL,
    n               int         NOT NULL CHECK (n BETWEEN 2 AND 4),
    row_no          int         NOT NULL,
    seat_from       int         NOT NULL,
    seat_to         int         NOT NULL,
    idempotency_key text        NOT NULL UNIQUE,
    created_at      timestamptz NOT NULL DEFAULT now(),
    CHECK (seat_to - seat_from + 1 = n)
);
COMMENT ON TABLE hold_groups IS 'booking: группа мест рядом (V3), места группы — строки holds с этим group_id';

-- Место группы ссылается на группу, у одиночного hold колонка пустая. Без DEFAULT добавление колонки мгновенное.
ALTER TABLE holds ADD COLUMN group_id uuid REFERENCES hold_groups (id);
