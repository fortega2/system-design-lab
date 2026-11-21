// Long-lived users with a cart held in one replica's memory (E4).
//
//   make load PHASE=01_load_balancing LOAD_SCRIPT=session.js RATE=200 DURATION=1m
//
// Each VU is one user: it keeps its cookies across iterations, adds one item
// per iteration and checks the cart it gets back. A 404 or a wrong count means
// the request reached a replica that does not hold the session: the user lost
// the cart and starts a new one.
import http from 'k6/http';
import { check, sleep } from 'k6';
import { Counter, Rate } from 'k6/metrics';

const BASE_URL = __ENV.BASE_URL || 'http://haproxy:8080';
const RATE = parseInt(__ENV.RATE || '200', 10);
const DURATION = __ENV.DURATION || '1m';
const USERS = parseInt(__ENV.USERS || '50', 10);
const THINK_MS = parseInt(__ENV.THINK_MS || '100', 10);

const sessionsCreated = new Counter('sessions_created');
const sessionsLost = new Counter('sessions_lost');
const cartOK = new Rate('cart_ok');

export const options = {
  noCookiesReset: true,
  summaryTrendStats: ['med', 'p(95)', 'p(99)', 'max'],
  scenarios: {
    users: {
      executor: 'constant-arrival-rate',
      rate: RATE,
      timeUnit: '1s',
      duration: DURATION,
      // Fixed pool: the same users come back all run long.
      preAllocatedVUs: USERS,
      maxVUs: USERS,
    },
  },
  thresholds: {
    cart_ok: ['rate>0.99'],
    http_req_failed: ['rate<0.01'],
  },
};

let expected = -1; // per VU: items this user believes are in the cart

function newSession() {
  const res = http.post(`${BASE_URL}/session`, null, { tags: { op: 'create' } });
  if (check(res, { 'session created': (r) => r.status === 201 })) {
    sessionsCreated.add(1);
    expected = 0;
  }
}

export default function () {
  step();
  // Without random think time k6 serves VUs in a fixed cycle, and a cycle that is
  // a multiple of the replica count makes round robin act sticky by accident.
  sleep((Math.random() * 2 * THINK_MS) / 1000);
}

function step() {
  if (expected < 0) {
    newSession();
    return;
  }
  const res = http.post(`${BASE_URL}/session/cart`, null, {
    tags: { op: 'add' },
    responseCallback: http.expectedStatuses(200, 404),
  });
  const instance = res.headers['X-Instance'] || 'none';
  const ok = res.status === 200 && res.json('cart') === expected + 1;
  cartOK.add(ok, { instance });
  if (ok) {
    expected++;
    return;
  }
  sessionsLost.add(1, { instance, status: String(res.status) });
  newSession();
}
