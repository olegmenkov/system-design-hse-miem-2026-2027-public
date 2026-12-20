// HW1, V3 «Друзья рядом» (spec/soldout-v3-adjacent.md), мероприятие 3 (make v3).
// sale:    V3_RATE итераций/с (300), 120 с: join → групповой hold → 40 % заказ и оплата, 60 % снятие.
// hot_row: 150 VU на ряд 1 сектора 78; удержанная группа сразу снимается.
// Пороги — лабораторные НФТ спецификации (NFR-V3-2, -4, -6).
import http from 'k6/http';
import { check } from 'k6';
import { Rate } from 'k6/metrics';
import { BASE_URL, EVENT_ID, uuid, join, sectorID, createOrder, pay } from './lib.js';

const RATE = parseInt(__ENV.V3_RATE || '300', 10);
const SALE_SECONDS = 120;
const SALE_SECTORS = 38;                  // 38 сидячих секторов, как в прод-модели
const CENTRAL_SECTORS = [18, 19, 20, 21]; // сюда идёт половина спроса (Д4)
const HOT_SECTOR = 78;                    // в фазе sale не участвует

// Доля 409 seats_contended среди групповых hold — NFR-V3-4.
const groupContended = new Rate('group_contended');

export const options = {
  scenarios: {
    sale: {
      executor: 'constant-arrival-rate',
      rate: RATE,
      timeUnit: '1s',
      duration: `${SALE_SECONDS}s`,
      preAllocatedVUs: 200,
      maxVUs: 1000,
      exec: 'sale',
    },
    hot_row: {
      executor: 'constant-vus',
      vus: 150,
      duration: '60s',
      startTime: `${SALE_SECONDS + 5}s`,
      exec: 'hotRow',
    },
  },
  thresholds: {
    http_req_failed: ['rate<0.001'],
    'http_req_duration{name:group_hold,scenario:sale}': ['p(95)<250', 'p(99)<500'],
    'http_req_duration{name:group_hold,scenario:hot_row}': ['p(99)<1000'],
    'http_req_duration{name:group_release}': ['p(99)<200'],
    'http_req_duration{name:order}': ['p(99)<300'],
    'http_req_duration{name:pay}': ['p(99)<1000'],
    'group_contended{scenario:sale}': ['rate<0.05'],
    'checks{check:group_contiguous}': ['rate>0.999'],
  },
  summaryTrendStats: ['avg', 'p(50)', 'p(95)', 'p(99)', 'max'],
};

// В seed мероприятие 3 не открыто; 409 — уже открыто.
export function setup() {
  const res = http.post(`${BASE_URL}/v1/admin/events/${EVENT_ID}/open`, null, { tags: { name: 'admin_open' } });
  check(res, { 'продажи открыты': (r) => r.status === 200 || r.status === 409 });
}

// N = 2 (55 %), 3 (20 %), 4 (25 %) — допущение Д2.
function randomN() {
  const r = Math.random();
  if (r < 0.55) return 2;
  if (r < 0.75) return 3;
  return 4;
}

// Половина запросов — в центральные секторы, остальные равномерно по 1..38 (Д4).
function randomSaleSector() {
  if (Math.random() < 0.5) {
    return sectorID(CENTRAL_SECTORS[Math.floor(Math.random() * CENTRAL_SECTORS.length)]);
  }
  return sectorID(1 + Math.floor(Math.random() * SALE_SECTORS));
}

function groupHold(userId, token, sector, n, row, key) {
  const body = { event_id: EVENT_ID, sector_id: sector, user_id: userId, n: n };
  if (row) body.row = row;
  return http.post(`${BASE_URL}/v1/hold-groups`, JSON.stringify(body), {
    headers: { 'Content-Type': 'application/json', 'X-Admission-Token': token, 'Idempotency-Key': key },
    tags: { name: 'group_hold' },
  });
}

function releaseGroup(groupId) {
  return http.del(`${BASE_URL}/v1/hold-groups/${groupId}`, null, { tags: { name: 'group_release' } });
}

function errorCode(res) {
  try {
    return res.json('error.code');
  } catch (e) {
    return '';
  }
}

// Групповой hold с проверками; возвращает группу или null.
function tryGroup(userId, token, sector, n, row) {
  const key = uuid();
  const res = groupHold(userId, token, sector, n, row, key);
  groupContended.add(res.status === 409 && errorCode(res) === 'seats_contended');
  if (res.status !== 201) {
    check(res, { 'group 409 (нет отрезка или проиграл гонку) — допустимо': (r) => r.status === 409 });
    return null;
  }
  const g = res.json();
  // I8 по ответу: N мест подряд.
  check(g, { group_contiguous: (x) => x.holds.length === n && x.seat_to - x.seat_from + 1 === n });
  // 1 % запросов повторяем с тем же ключом — та же группа, 200 (NFR-V3-7).
  if (Math.random() < 0.01) {
    const again = groupHold(userId, token, sector, n, row, key);
    check(again, { 'повтор ключа → та же группа': (r) => r.status === 200 && r.json('id') === g.id });
  }
  return g;
}

export function sale() {
  const userId = uuid();
  const token = join(userId);
  if (!token) return;
  const row = Math.random() < 0.3 ? 1 : 0; // 30 % хотят только первый ряд (Д3)
  const g = tryGroup(userId, token, randomSaleSector(), randomN(), row);
  if (!g) return;

  if (Math.random() >= 0.4) {
    const r = releaseGroup(g.id);
    check(r, { 'group release 204': (x) => x.status === 204 });
    return;
  }
  const o = createOrder(userId, g.holds.map((h) => h.id));
  check(o, { 'order 201': (r) => r.status === 201 });
  if (o.status !== 201) return;
  const p = pay(o.json('id'), uuid());
  check(p, { 'pay 200 → paid': (r) => r.status === 200 && r.json('status') === 'paid' });
}

export function hotRow() {
  const userId = uuid();
  const token = join(userId);
  if (!token) return;
  const g = tryGroup(userId, token, sectorID(HOT_SECTOR), randomN(), 1);
  if (g) {
    releaseGroup(g.id);
  }
}
