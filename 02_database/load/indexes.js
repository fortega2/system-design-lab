// Indexes (E5): list the newest items of a random name, and insert into the same names.
//
//   make load PHASE=02_database LOAD_SCRIPT=indexes.js RATE=200 DURATION=1m WRITE_RATIO=0.1
//
// Names match indexes/seed.sql, so every read finds ~rows/10000 candidates.
import http from 'k6/http';
import { check } from 'k6';

const BASE_URL = __ENV.BASE_URL || 'http://haproxy:8080';
const RATE = parseInt(__ENV.RATE || '200', 10);
const DURATION = __ENV.DURATION || '1m';
const MAX_VUS = parseInt(__ENV.MAX_VUS || '500', 10);
const WRITE_RATIO = parseFloat(__ENV.WRITE_RATIO || '0.1');
const NAMES = 10000;

const JSON_HEADERS = { 'Content-Type': 'application/json' };

export const options = {
  discardResponseBodies: true,
  summaryTrendStats: ['med', 'p(95)', 'p(99)', 'max'],
  scenarios: {
    indexes: {
      executor: 'constant-arrival-rate',
      rate: RATE,
      timeUnit: '1s',
      duration: DURATION,
      preAllocatedVUs: Math.min(50, MAX_VUS),
      maxVUs: MAX_VUS,
    },
  },
  thresholds: {
    http_req_failed: ['rate<0.01'],
    'http_req_duration{name:GET /items?name}': ['p(95)<100'],
    // Also makes k6 report write latency on its own.
    'http_req_duration{name:POST /items}': ['p(95)<100'],
  },
};

function randomName() {
  return `user-${Math.floor(Math.random() * NAMES)}`;
}

export default function () {
  if (Math.random() < WRITE_RATIO) {
    const res = http.post(
      `${BASE_URL}/items`,
      JSON.stringify({ name: randomName(), value: 'k6' }),
      { headers: JSON_HEADERS, tags: { name: 'POST /items' } },
    );
    check(res, { 'created 201': (r) => r.status === 201 });
    return;
  }

  const res = http.get(`${BASE_URL}/items?name=${randomName()}&limit=20`, {
    tags: { name: 'GET /items?name' },
  });
  check(res, { 'list 200': (r) => r.status === 200 });
}
