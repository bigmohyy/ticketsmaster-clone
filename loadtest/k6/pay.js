// Payments under load (docs/api-design.md 7.5, step 4d, P1-P5 A/B): every
// fan buys from the big event (no fight over tickets: each fan looks in a
// section of its own, P1 A) and pays in the way the runner's plan gives it
// (P2 A, by fan number: /out/pay-plan.json, written by loadtest/run):
//
//   normal              pays once
//   double_tap          two POST /payments at once (one payment), then
//                       completes fakepay's page twice at once
//   send_twice          fakepay sends the webhook twice (same event ID)
//   fail_first          fakepay's first 1-5 deliveries fail, then retries
//   delayed             the webhook comes 5-15 s late, the fan polling
//   declined_then_paid  declined at fakepay, then a second payment, paid
//   resend              pays once; the runner resends the delivered event
//   late                (-expiry) pays 5 s before the page ends, its
//                       webhook coming after the grace: a refund owed,
//                       then refunded by the worker
//   abandoned           (-expiry) opens the page and never pays: the
//                       payment fails when its page ends
//
// A busy answer (429, 503, a dropped connection) is waited out as in the
// rush (Retry-After, up to 3 minutes in all); a hold refused as taken (409)
// is tried again in the fan's section, 5 times at most. The runner's SQL
// check and its per-fan comparison decide whether the run passed; what k6
// saw is reported beside them.
//
// Run by the runner, not by hand: go run ./loadtest/run pay
import http from 'k6/http';
import { sleep } from 'k6';
import exec from 'k6/execution';
import { SharedArray } from 'k6/data';
import { Counter } from 'k6/metrics';

const manifest = JSON.parse(open('/out/manifest.json'));
const plan = JSON.parse(open(__ENV.PLAN || '/out/pay-plan.json'));
const SERVERS = (__ENV.API_URLS || 'http://lt-api-1:8081,http://lt-api-2:8081').split(',');
const FAKEPAY = __ENV.FAKEPAY_URL || 'http://lt-fakepay:8090';
const ORIGIN = __ENV.ORIGIN || 'http://loadtest.local';
const RESULTS = __ENV.RESULTS || '/out/results/pay.json';
const EVENT = plan.event_id;
const FANS = plan.fans.length;
const MAX_TRIES = 5; // holds refused because the tickets were taken (409)
const BUSY_BUDGET_MS = 3 * 60 * 1000; // how long a fan keeps going through busy answers
const ORDER_WAIT_S = 90; // fail_first 5 retries for about 31 s, delayed up to 15 s
const END_WAIT_S = 300; // late and abandoned: the page's end, the grace, the refund

// The fans of the plan, in its order (fans.csv from its first row).
const fans = new SharedArray('fans', () => {
  const lines = open('/out/' + manifest.fans_file).trim().split('\n');
  if (lines[0].trim() !== 'user_id,email,cookie') {
    throw new Error('fans file: unexpected header ' + lines[0]);
  }
  return plan.fans.map((p, i) => {
    const [userID, , cookie] = lines[i + 1].trim().split(',');
    if (userID !== String(p.user_id)) {
      throw new Error(`plan fan ${i + 1} is user ${p.user_id}, fans.csv has ${userID}`);
    }
    return { cookie, ...p };
  });
});

const ENDPOINTS = [
  'GET /events/{id}/sections/{id}',
  'POST /holds',
  'POST /payments',
  'POST /payments (2nd tap)',
  'POST fakepay /sessions/{id}/complete',
  'POST fakepay /sessions/{id}/complete (2nd tap)',
  'GET /payments/{id}',
];
const STATUSES = ['0', '200', '201', '400', '401', '403', '404', '409', '410', '429', '500', '502', '503', '504', 'other'];
const BEHAVIOURS = ['normal', 'double_tap', 'send_twice', 'fail_first', 'delayed', 'declined_then_paid', 'resend', 'late', 'abandoned'];
const OUTCOMES = ['bought', 'refunded', 'abandoned', 'no_hold', 'gave_up', 'failed'];

const answers = new Counter('answers'); // tags: endpoint, status
const outcomes = new Counter('fans'); // tags: behaviour, outcome
const twoPayments = new Counter('double_tap_two_payments'); // the two taps got different payments

const thresholds = { 'double_tap_two_payments': ['count>=0'] };
for (const e of ENDPOINTS) {
  thresholds[`http_req_duration{endpoint:${e}}`] = ['max>=0'];
  for (const s of STATUSES) {
    thresholds[`answers{endpoint:${e},status:${s}}`] = ['count>=0'];
  }
}
for (const b of BEHAVIOURS) {
  for (const o of OUTCOMES) {
    thresholds[`fans{behaviour:${b},outcome:${o}}`] = ['count>=0'];
  }
}

export const options = {
  scenarios: {
    pay: { executor: 'per-vu-iterations', vus: FANS, iterations: 1, maxDuration: '20m' },
  },
  thresholds,
  summaryTrendStats: ['med', 'p(95)', 'p(99)', 'max'],
  // Tags that become Prometheus labels when the runner sends k6's metrics
  // there (step 4e): no URL, whose IDs would make a series per page.
  systemTags: ['status', 'method', 'scenario', 'expected_response'],
};

const statusTag = (res) => (STATUSES.includes(String(res.status)) ? String(res.status) : 'other');
const json = (res) => {
  try {
    return res.json();
  } catch (e) {
    return null;
  }
};

export default function () {
  const fan = fans[exec.vu.idInTest - 1];
  let turn = exec.vu.idInTest % SERVERS.length; // alternates per request
  const server = () => SERVERS[turn++ % SERVERS.length];
  const cookie = `${manifest.session_cookie}=${fan.cookie}`;
  const done = (outcome, why) => {
    if (outcome === 'failed') {
      console.warn(`fan ${fan.user_id} (${fan.behaviour}) failed: ${why}`);
    }
    outcomes.add(1, { behaviour: fan.behaviour, outcome });
  };

  const request = (method, url, endpoint, body) => {
    const headers = { Cookie: cookie };
    if (method !== 'GET') {
      headers.Origin = ORIGIN;
      headers['Content-Type'] = 'application/json';
    }
    return {
      method,
      url,
      body: body === undefined ? null : JSON.stringify(body),
      params: { headers, tags: { endpoint }, timeout: '30s' },
    };
  };
  const count = (res, endpoint) => answers.add(1, { endpoint, status: statusTag(res) });
  const call = (method, url, endpoint, body) => {
    const r = request(method, url, endpoint, body);
    const res = http.request(r.method, r.url, r.body, r.params);
    count(res, endpoint);
    return res;
  };
  // complete is the fan on fakepay's page: no cookie, no Origin.
  const completeRequest = (session, knobs, endpoint) => ({
    method: 'POST',
    url: `${FAKEPAY}/sessions/${session}/complete`,
    body: JSON.stringify(knobs),
    params: { headers: { 'Content-Type': 'application/json' }, tags: { endpoint }, timeout: '30s' },
  });
  const complete = (session, knobs) => {
    const endpoint = 'POST fakepay /sessions/{id}/complete';
    const r = completeRequest(session, knobs, endpoint);
    const res = http.request(r.method, r.url, r.body, r.params);
    count(res, endpoint);
    return res;
  };

  const giveUpAt = Date.now() + BUSY_BUDGET_MS;
  const waitIfBusy = (res) => {
    if (res.status !== 0 && res.status !== 429 && res.status !== 503) {
      return false;
    }
    const after = parseFloat(res.headers['Retry-After']);
    sleep((after > 0 ? Math.min(after, 10) : 1) + Math.random());
    return true;
  };
  const patient = () => Date.now() < giveUpAt;

  // The hold: the fan's section, its available seats, 1 to 4 of them from
  // a random point.
  let hold = null;
  let conflicts = 0;
  while (hold === null) {
    if (!patient()) return done('gave_up');
    const list = call('GET', `${server()}/api/v1/events/${EVENT}/sections/${fan.section_id}`, 'GET /events/{id}/sections/{id}');
    if (waitIfBusy(list)) continue;
    if (list.status !== 200) return done('failed', `section detail ${list.status}`);
    const open = ((json(list) || {}).seats || []).filter((s) => s.status === 'available' && s.ticket_id).map((s) => s.ticket_id);
    if (open.length === 0) return done('failed', 'no seat available in its section');
    const want = Math.min(fan.tickets, open.length);
    const start = Math.floor(Math.random() * (open.length - want + 1));
    const res = call('POST', `${server()}/api/v1/holds`, 'POST /holds', { event_id: EVENT, ticket_ids: open.slice(start, start + want) });
    if (res.status === 201) {
      hold = json(res);
    } else if (res.status === 409) {
      if (++conflicts >= MAX_TRIES) return done('no_hold');
    } else if (!waitIfBusy(res)) {
      return done('failed', `hold ${res.status}`);
    }
  }

  // startPayment is POST /payments until an answer that isn't busy.
  const startPayment = () => {
    for (;;) {
      if (!patient()) return { gaveUp: true };
      const res = call('POST', `${server()}/api/v1/payments`, 'POST /payments', { hold_id: hold.hold_id });
      if (res.status === 201 || res.status === 200) return { payment: json(res) };
      if (!waitIfBusy(res)) return { status: res.status };
    }
  };
  // pollPayment polls GET /payments/{id} until want(payment) or the time
  // is up; returns the last payment read.
  const pollPayment = (id, want, seconds) => {
    let last = null;
    for (let waited = 0; waited < seconds; waited += 0.5) {
      const res = call('GET', `${server()}/api/v1/payments/${id}`, 'GET /payments/{id}');
      if (res.status === 200) {
        last = json(res);
        if (last && want(last)) return last;
      } else {
        waitIfBusy(res);
      }
      sleep(0.5);
    }
    return last;
  };
  const sessionOf = (payment) => payment.checkout_url.substring(payment.checkout_url.lastIndexOf('/') + 1);
  const hasOrder = (p) => p.status === 'succeeded' && p.order_id;
  const settled = (p) => p.status !== 'pending';
  // payAndWait completes the page with the knobs and waits for the order.
  const payAndWait = (payment, knobs) => {
    const paid = complete(sessionOf(payment), { outcome: 'succeeded', ...knobs });
    if (paid.status !== 200) return done('failed', `complete ${paid.status}`);
    const p = pollPayment(payment.payment_id, (x) => hasOrder(x) || (settled(x) && x.status !== 'succeeded'), ORDER_WAIT_S);
    if (p && hasOrder(p)) return done('bought');
    return done('failed', `payment ${p ? p.status : 'unread'} after ${ORDER_WAIT_S} s`);
  };

  let payment;
  if (fan.behaviour === 'double_tap') {
    const taps = http.batch([
      request('POST', `${server()}/api/v1/payments`, 'POST /payments', { hold_id: hold.hold_id }),
      request('POST', `${server()}/api/v1/payments`, 'POST /payments (2nd tap)', { hold_id: hold.hold_id }),
    ]);
    count(taps[0], 'POST /payments');
    count(taps[1], 'POST /payments (2nd tap)');
    const got = taps.filter((r) => r.status === 200 || r.status === 201).map(json).filter((p) => p && p.checkout_url);
    if (got.length === 2 && got[0].payment_id !== got[1].payment_id) {
      twoPayments.add(1);
      return done('failed', `two payments ${got[0].payment_id} and ${got[1].payment_id}`);
    }
    if (got.length === 0) {
      const s = startPayment(); // both taps busy: an ordinary retry
      if (s.gaveUp) return done('gave_up');
      if (!s.payment) return done('failed', `payment ${s.status}`);
      got.push(s.payment);
    }
    payment = got[0];
    const session = sessionOf(payment);
    const pays = http.batch([
      completeRequest(session, { outcome: 'succeeded' }, 'POST fakepay /sessions/{id}/complete'),
      completeRequest(session, { outcome: 'succeeded' }, 'POST fakepay /sessions/{id}/complete (2nd tap)'),
    ]);
    count(pays[0], 'POST fakepay /sessions/{id}/complete');
    count(pays[1], 'POST fakepay /sessions/{id}/complete (2nd tap)');
    if (pays[0].status !== 200 && pays[1].status !== 200) return done('failed', `completes ${pays[0].status}, ${pays[1].status}`);
    const p = pollPayment(payment.payment_id, (x) => hasOrder(x) || (settled(x) && x.status !== 'succeeded'), ORDER_WAIT_S);
    return p && hasOrder(p) ? done('bought') : done('failed', `payment ${p ? p.status : 'unread'}`);
  }

  const s = startPayment();
  if (s.gaveUp) return done('gave_up');
  if (!s.payment || !s.payment.checkout_url) return done('failed', `payment ${s.status}`);
  payment = s.payment;

  switch (fan.behaviour) {
    case 'send_twice':
      return payAndWait(payment, { send_twice: true });
    case 'fail_first':
      return payAndWait(payment, { fail_first_deliveries: fan.fail_first });
    case 'delayed':
      return payAndWait(payment, { webhook_delay_seconds: fan.delay_seconds });
    case 'declined_then_paid': {
      const declined = complete(sessionOf(payment), { outcome: 'declined' });
      if (declined.status !== 200) return done('failed', `decline ${declined.status}`);
      const p = pollPayment(payment.payment_id, settled, ORDER_WAIT_S);
      if (!p || p.status !== 'failed') return done('failed', `declined payment ${p ? p.status : 'unread'}`);
      const again = startPayment();
      if (again.gaveUp) return done('gave_up');
      if (!again.payment || !again.payment.checkout_url) return done('failed', `second payment ${again.status}`);
      if (again.payment.payment_id === payment.payment_id) return done('failed', 'the second payment is the declined one');
      return payAndWait(again.payment, {});
    }
    case 'late': {
      // Pay 5 s before the page ends, the webhook after the grace.
      const endsAt = Date.parse(payment.expires_at);
      sleep(Math.max(0, (endsAt - Date.now()) / 1000 - 5));
      const paid = complete(sessionOf(payment), { outcome: 'succeeded', webhook_delay_seconds: fan.delay_seconds });
      if (paid.status !== 200) return done('failed', `late complete ${paid.status}`);
      const p = pollPayment(payment.payment_id, (x) => x.status === 'refunded' || Boolean(x.order_id), END_WAIT_S);
      if (p && p.status === 'refunded' && !p.order_id) return done('refunded');
      return done('failed', `late payment ${p ? p.status : 'unread'}${p && p.order_id ? ' with an order' : ''}`);
    }
    case 'abandoned': {
      const p = pollPayment(payment.payment_id, settled, END_WAIT_S);
      if (p && p.status === 'failed') return done('abandoned');
      return done('failed', `abandoned payment ${p ? p.status : 'unread'}`);
    }
    default: // normal, resend (the runner resends once the event is delivered)
      return payAndWait(payment, {});
  }
}

// handleSummary writes k6's whole summary for the runner's report.
export function handleSummary(data) {
  return {
    [RESULTS]: JSON.stringify(data, null, 2),
    stdout: `k6 finished: summary in ${RESULTS}\n`,
  };
}
