// Failover (E4): half reads, half writes, every acknowledged write logged by id.
//
//   make load PHASE=02_database/patroni LOAD_SCRIPT=failover.js RATE=300 DURATION=2m WRITE_RATIO=0.5 RUN_ID=e4a-1
//
// Writes carry name=RUN_ID and a unique value. Comparing the ACK (id, value) pairs with
// the rows named RUN_ID on the new primary gives lost writes and phantoms; ids alone can
// collide when two primaries write at once.
import http from 'k6/http';
import { check } from 'k6';
import { Counter } from 'k6/metrics';

const BASE_URL = __ENV.BASE_URL || 'http://haproxy:8080';
const RATE = parseInt(__ENV.RATE || '300', 10);
const DURATION = __ENV.DURATION || '2m';
const MAX_VUS = parseInt(__ENV.MAX_VUS || '500', 10);
const WRITE_RATIO = parseFloat(__ENV.WRITE_RATIO || '0.5');
const RUN_ID = __ENV.RUN_ID || 'manual';
const SEED_ITEMS = 100;
// A frozen primary would otherwise hold each VU for k6's 60 s default.
const TIMEOUT = '10s';

const JSON_HEADERS = { 'Content-Type': 'application/json' };

const writesAcked = new Counter('writes_acked');
const writesFailed = new Counter('writes_failed');

export const options = {
  summaryTrendStats: ['med', 'p(95)', 'p(99)', 'max'],
  scenarios: {
    failover: {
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
  },
};

export function setup() {
  const ids = [];
  for (let i = 0; i < SEED_ITEMS; i++) {
    const res = http.post(
      `${BASE_URL}/items`,
      JSON.stringify({ name: `seed-${RUN_ID}`, value: 'k6' }),
      { headers: JSON_HEADERS },
    );
    if (res.status !== 201) {
      throw new Error(`seeding items: POST /items returned ${res.status}`);
    }
    ids.push(res.json('id'));
  }
  return { ids };
}

export default function (data) {
  if (Math.random() < WRITE_RATIO) {
    const value = `${__VU}-${__ITER}`;
    const res = http.post(
      `${BASE_URL}/items`,
      JSON.stringify({ name: RUN_ID, value }),
      { headers: JSON_HEADERS, timeout: TIMEOUT, tags: { name: 'POST /items' } },
    );
    if (check(res, { 'created 201': (r) => r.status === 201 })) {
      writesAcked.add(1);
      console.log(`ACK ${res.json('id')} ${value} ${Date.now()}`);
    } else {
      writesFailed.add(1);
      console.log(`FAIL ${res.status} ${Date.now()}`);
    }
    return;
  }

  const id = data.ids[Math.floor(Math.random() * data.ids.length)];
  const res = http.get(`${BASE_URL}/items/${id}`, {
    timeout: TIMEOUT,
    tags: { name: 'GET /items/{id}' },
  });
  check(res, { 'read 200': (r) => r.status === 200 });
}
