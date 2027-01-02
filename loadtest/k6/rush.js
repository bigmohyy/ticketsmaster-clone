// The on-sale rush (docs/api-design.md 7.5, step 4c, R2-R4 A): every fan
// starts in the same second and buys the rush event's tickets, through both
// API servers (each request to the other server than the one before, K2 A).
//
// A fan wants 1 to 4 tickets (40/30/20/10%), lists the tickets best first,
// takes its number from a random point among the first 50 listed, and holds
// them; taken already (409), it lists again, up to 5 tries. A busy answer
// (429 or 503 from a server's limits, or a dropped connection) isn't a try:
// the fan waits for Retry-After (1 s without one) plus up to 1 s more, as a
// person pressing again would, and goes on, for at most 3 minutes in all.
// With a hold, it pays: starts the payment, completes fakepay's checkout,
// and waits for the order. Each fan is one virtual user with a generated
// session (loadtest/gen).
//
// Run by the rush runner, not by hand: go run ./loadtest/run rush
import http from 'k6/http';
import { sleep } from 'k6';
import exec from 'k6/execution';
import { SharedArray } from 'k6/data';
import { Counter } from 'k6/metrics';

const manifest = JSON.parse(open('/out/manifest.json'));
const FANS = parseInt(__ENV.FANS || '2000', 10);
const FIRST_FAN = parseInt(__ENV.FIRST_FAN || '1', 10); // 1-based, in fans.csv
const SERVERS = (__ENV.API_URLS || 'http://lt-api-1:8081,http://lt-api-2:8081').split(',');
const FAKEPAY = __ENV.FAKEPAY_URL || 'http://lt-fakepay:8090';
const ORIGIN = __ENV.ORIGIN || 'http://loadtest.local';
const RESULTS = __ENV.RESULTS || '/out/results/rush.json';
const EVENT = manifest.rush_event.event_id;
const MAX_TRIES = 5; // holds refused because the tickets were taken (409)
const BUSY_BUDGET_MS = 3 * 60 * 1000; // how long a fan keeps going through busy answers
const PICK_FROM = 50; // a fan takes its tickets from a random point among the first 50 listed

// The fans, read once and shared by every virtual user.
const fans = new SharedArray('fans', () => {
  const lines = open('/out/' + manifest.fans_file).trim().split('\n');
  if (lines[0].trim() !== 'user_id,email,cookie') {
    throw new Error('fans file: unexpected header ' + lines[0]);
  }
  const rows = lines.slice(FIRST_FAN, FIRST_FAN + FANS).map((line) => {
    const [userID, email, cookie] = line.trim().split(',');
    return { userID, email, cookie };
  });
  if (rows.length !== FANS) {
    throw new Error(`fans file: ${rows.length} fans from ${FIRST_FAN}, want ${FANS}`);
  }
  return rows;
});

// The endpoints, as the report names them, and the statuses it counts one
// by one (any other is counted as "other"). k6 keeps a counter per tag
// combination only for those named in a threshold, so each gets one that
// always passes: nothing in the report fails a run (K6 A).
const ENDPOINTS = [
  'GET /events/{id}',
  'GET /events/{id}/tickets',
  'POST /holds',
  'POST /payments',
  'POST fakepay /sessions/{id}/complete',
  'GET /payments/{id}',
];
const STATUSES = ['0', '200', '201', '400', '401', '403', '404', '409', '410', '429', '500', '502', '503', '504', 'other'];

const answers = new Counter('answers'); // tags: endpoint, status
const outcomes = new Counter('fans'); // tags: outcome
const ticketsBought = new Counter('tickets_bought');
const OUTCOMES = ['bought', 'sold_out', 'refused', 'gave_up', 'failed'];

const thresholds = {};
for (const e of ENDPOINTS) {
  thresholds[`http_req_duration{endpoint:${e}}`] = ['max>=0'];
  for (const s of STATUSES) {
    thresholds[`answers{endpoint:${e},status:${s}}`] = ['count>=0'];
  }
}
for (const o of OUTCOMES) {
  thresholds[`fans{outcome:${o}}`] = ['count>=0'];
}

export const options = {
  scenarios: {
    // Every virtual user is prepared first, then all start together.
    rush: { executor: 'per-vu-iterations', vus: FANS, iterations: 1, maxDuration: '15m' },
  },
  thresholds,
  summaryTrendStats: ['med', 'p(95)', 'p(99)', 'max'],
  // Tags that become Prometheus labels when the runner sends k6's metrics
  // there (step 4e): no URL, whose IDs would make a series per page.
  systemTags: ['status', 'method', 'scenario', 'expected_response'],
};

// fan runs one fan's purchase.
export default function () {
  const fan = fans[exec.vu.idInTest - 1];
  let turn = exec.vu.idInTest % SERVERS.length; // alternates per request
  const server = () => SERVERS[turn++ % SERVERS.length];
  const cookie = `${manifest.session_cookie}=${fan.cookie}`;

  const call = (method, url, endpoint, body) => {
    const headers = { Cookie: cookie };
    if (method !== 'GET') {
      headers.Origin = ORIGIN;
      headers['Content-Type'] = 'application/json';
    }
    const res = http.request(method, url, body === undefined ? null : JSON.stringify(body), {
      headers,
      tags: { endpoint },
      timeout: '30s',
    });
    const status = STATUSES.includes(String(res.status)) ? String(res.status) : 'other';
    answers.add(1, { endpoint, status });
    return res;
  };
  const json = (res) => {
    try {
      return res.json();
    } catch (e) {
      return null;
    }
  };
  const done = (outcome) => outcomes.add(1, { outcome });

  const giveUpAt = Date.now() + BUSY_BUDGET_MS;
  // waitIfBusy reports whether res is a busy answer, a refusal that isn't
  // about the fan's request (a server's limits, 429 or 503, or a dropped
  // connection, 0), and if so waits before the fan tries again. patient
  // says whether the fan still has time left for busy answers.
  const waitIfBusy = (res) => {
    if (res.status !== 0 && res.status !== 429 && res.status !== 503) {
      return false;
    }
    const after = parseFloat(res.headers['Retry-After']);
    sleep((after > 0 ? Math.min(after, 10) : 1) + Math.random());
    return true;
  };
  const patient = () => Date.now() < giveUpAt;

  let want = wantedCount();
  for (;;) {
    const page = call('GET', `${server()}/api/v1/events/${EVENT}`, 'GET /events/{id}');
    if (!waitIfBusy(page)) break;
    if (!patient()) return done('gave_up');
  }

  let hold = null;
  let conflicts = 0;
  while (hold === null) {
    if (!patient()) return done('gave_up');
    const list = call('GET', `${server()}/api/v1/events/${EVENT}/tickets?sort=best&limit=100`, 'GET /events/{id}/tickets');
    if (waitIfBusy(list)) continue;
    if (list.status !== 200) return done('failed');
    const open = ((json(list) || {}).tickets || []).filter((t) => !t.presale).map((t) => t.ticket_id);
    if (open.length === 0) {
      return done('sold_out');
    }
    want = Math.min(want, open.length);
    const start = Math.floor(Math.random() * (Math.min(PICK_FROM, open.length) - want + 1));
    const res = call('POST', `${server()}/api/v1/holds`, 'POST /holds', {
      event_id: EVENT,
      ticket_ids: open.slice(start, start + want),
    });
    if (res.status === 201) {
      hold = json(res);
    } else if (res.status === 409) {
      if (++conflicts >= MAX_TRIES) return done('refused');
    } else if (!waitIfBusy(res)) {
      return done('failed');
    }
  }

  let payment = null;
  while (payment === null) {
    if (!patient()) return done('gave_up');
    const res = call('POST', `${server()}/api/v1/payments`, 'POST /payments', { hold_id: hold.hold_id });
    if (res.status === 201 || res.status === 200) {
      payment = json(res);
    } else if (!waitIfBusy(res)) {
      return done('failed');
    }
  }
  if (!payment || !payment.checkout_url) {
    return done('failed');
  }

  // fakepay's checkout page, as the fan: no cookie, no Origin. The URL
  // points at fakepay's address from this machine; inside the stack's
  // network it is lt-fakepay.
  const session = payment.checkout_url.substring(payment.checkout_url.lastIndexOf('/') + 1);
  const paid = http.post(`${FAKEPAY}/sessions/${session}/complete`, JSON.stringify({ outcome: 'succeeded' }), {
    headers: { 'Content-Type': 'application/json' },
    tags: { endpoint: 'POST fakepay /sessions/{id}/complete' },
    timeout: '30s',
  });
  answers.add(1, {
    endpoint: 'POST fakepay /sessions/{id}/complete',
    status: STATUSES.includes(String(paid.status)) ? String(paid.status) : 'other',
  });
  if (paid.status !== 200) {
    return done('failed');
  }

  // The webhook turns the payment into an order; poll until it has.
  for (let waited = 0; waited < 60; waited += 0.5) {
    const res = call('GET', `${server()}/api/v1/payments/${payment.payment_id}`, 'GET /payments/{id}');
    const p = res.status === 200 ? json(res) : null;
    if (p && p.status === 'succeeded' && p.order_id) {
      ticketsBought.add(want);
      return done('bought');
    }
    if (p && p.status !== 'pending') {
      return done('failed');
    }
    sleep(0.5);
  }
  return done('failed');
}

// wantedCount is how many tickets a fan wants: 1 to 4, 40/30/20/10%.
function wantedCount() {
  const r = Math.random();
  if (r < 0.4) return 1;
  if (r < 0.7) return 2;
  if (r < 0.9) return 3;
  return 4;
}

// handleSummary writes k6's whole summary for the runner's report, instead
// of k6's own end-of-test text (a line per threshold).
export function handleSummary(data) {
  return {
    [RESULTS]: JSON.stringify(data, null, 2),
    stdout: `k6 finished: summary in ${RESULTS}\n`,
  };
}
