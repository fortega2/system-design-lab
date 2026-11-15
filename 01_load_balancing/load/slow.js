// Bimodal /slow workload: mostly fast requests with a few slow ones mixed in.
//
//   make load PHASE=01_load_balancing LOAD_SCRIPT=slow.js RATE=300 DURATION=2m
//   SLOW_RATIO=0.1 FAST_MS=10 SLOW_MS=500 by default
import http from 'k6/http';
import { check } from 'k6';

const BASE_URL = __ENV.BASE_URL || 'http://haproxy:8080';
const RATE = parseInt(__ENV.RATE || '300', 10);
const DURATION = __ENV.DURATION || '2m';
const MAX_VUS = parseInt(__ENV.MAX_VUS || '500', 10);
const SLOW_RATIO = parseFloat(__ENV.SLOW_RATIO || '0.1');
const FAST_MS = parseInt(__ENV.FAST_MS || '10', 10);
const SLOW_MS = parseInt(__ENV.SLOW_MS || '500', 10);

export const options = {
  discardResponseBodies: true,
  summaryTrendStats: ['avg', 'min', 'med', 'p(95)', 'p(99)', 'max'],
  scenarios: {
    bimodal: {
      executor: 'constant-arrival-rate',
      rate: RATE,
      timeUnit: '1s',
      duration: DURATION,
      preAllocatedVUs: Math.min(100, MAX_VUS),
      maxVUs: MAX_VUS,
    },
  },
  // Per-kind thresholds make k6 print each kind's latency separately: what
  // matters is whether fast requests get stuck behind slow ones.
  thresholds: {
    http_req_failed: ['rate<0.01'],
    'http_req_duration{kind:fast}': [`p(99)<${FAST_MS * 3}`],
    'http_req_duration{kind:slow}': [`p(99)<${SLOW_MS * 1.5}`],
  },
};

export default function () {
  const kind = Math.random() < SLOW_RATIO ? 'slow' : 'fast';
  const ms = kind === 'slow' ? SLOW_MS : FAST_MS;
  const res = http.get(`${BASE_URL}/slow?ms=${ms}`, { tags: { name: 'GET /slow', kind } });
  check(res, { 'slow 200': (r) => r.status === 200 });
}
