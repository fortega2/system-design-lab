// Read-your-writes (E3): each iteration creates an item and reads it right back.
//
//   make load PHASE=02_database LOAD_SCRIPT=ryw.js RATE=1000 DURATION=1m READ_DELAY_MS=5
//
// A 404 on the read means it reached a replica that has not replayed the write.
// Cookies stay per VU, so READ_YOUR_WRITES=lsn gets its token back.
import http from 'k6/http';
import { check, sleep } from 'k6';
import { Counter, Rate, Trend } from 'k6/metrics';

const BASE_URL = __ENV.BASE_URL || 'http://haproxy:8080';
const RATE = parseInt(__ENV.RATE || '200', 10);
const DURATION = __ENV.DURATION || '1m';
const MAX_VUS = parseInt(__ENV.MAX_VUS || '500', 10);
const READ_DELAY_MS = parseInt(__ENV.READ_DELAY_MS || '0', 10);

const JSON_HEADERS = { 'Content-Type': 'application/json' };

const rywOK = new Rate('ryw_ok');
const rywMiss = new Counter('ryw_miss');
const writeDuration = new Trend('ryw_write_duration', true);
const readDuration = new Trend('ryw_read_duration', true);

export const options = {
  noCookiesReset: true,
  summaryTrendStats: ['med', 'p(95)', 'p(99)', 'max'],
  scenarios: {
    pairs: {
      executor: 'constant-arrival-rate',
      rate: RATE,
      timeUnit: '1s',
      duration: DURATION,
      preAllocatedVUs: Math.min(50, MAX_VUS),
      maxVUs: MAX_VUS,
    },
  },
  // Reference values; they never abort the run.
  thresholds: {
    ryw_ok: ['rate>0.999'],
    http_req_failed: ['rate<0.01'],
  },
};

export default function () {
  const w = http.post(
    `${BASE_URL}/items`,
    JSON.stringify({ name: 'ryw', value: `${__VU}-${__ITER}` }),
    { headers: JSON_HEADERS, tags: { name: 'POST /items' } },
  );
  if (!check(w, { 'created 201': (r) => r.status === 201 })) {
    return;
  }
  writeDuration.add(w.timings.duration);

  if (READ_DELAY_MS > 0) {
    sleep(READ_DELAY_MS / 1000);
  }
  const r = http.get(`${BASE_URL}/items/${w.json('id')}`, {
    tags: { name: 'GET /items/{id}' },
    // A 404 is the stale read being measured, not a request failure.
    responseCallback: http.expectedStatuses(200, 404),
  });
  readDuration.add(r.timings.duration);
  rywOK.add(r.status === 200);
  if (r.status === 404) {
    rywMiss.add(1);
  }
}
