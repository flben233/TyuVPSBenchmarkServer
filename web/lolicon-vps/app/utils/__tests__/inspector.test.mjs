import test from "node:test";
import assert from "node:assert/strict";
import {
  mergeHostData,
  normalizeHostData,
  normalizeRouteRecords,
  normalizeVisitorHost,
} from "../inspector.js";

test("normalizeHostData parses status array with numeric coercion and zero defaults", () => {
  const result = normalizeHostData({
    id: "1",
    name: "Node A",
    sent: "1024.5",
    recv: "1000",
    loss: "2.4",
    status: [
      { cpu: "12.5", mem: 30, upload: "1.5", download: "10.25", time: "t1" },
      { cpu: "abc", time: "t2" },
      { time: "t3" },
    ],
  });

  assert.equal(result.sent, 1024.5);
  assert.equal(result.recv, 1000);
  assert.equal(result.loss, 2.4);
  assert.deepEqual(result.status, [
    { cpu: 12.5, mem: 30, upload: 1.5, download: 10.25, time: "t1" },
    { cpu: 0, mem: 0, upload: 0, download: 0, time: "t2" },
    { cpu: 0, mem: 0, upload: 0, download: 0, time: "t3" },
  ]);
});

test("normalizeHostData falls back to empty status for missing or non-array status", () => {
  assert.deepEqual(normalizeHostData().status, []);
  assert.deepEqual(normalizeHostData({ id: "1", name: "Node A" }).status, []);
  assert.deepEqual(normalizeHostData({ id: "1", status: "bad" }).status, []);
  assert.deepEqual(normalizeHostData({ id: "1", status: {} }).status, []);
});

test("normalizeHostData keeps ping point shape as a regression guard", () => {
  const result = normalizeHostData({
    id: "1",
    ping: [
      { host_id: "7", latency: "8.5", time: "t1" },
      { latency: 0, time: "t2" },
    ],
    status: "not-an-array",
  });

  assert.deepEqual(result.ping, [
    { hostId: 7, latency: 8.5, time: "t1" },
    { hostId: 0, latency: 0, time: "t2" },
  ]);
  assert.deepEqual(result.status, []);
  assert.deepEqual(normalizeHostData({ id: "1", ping: "bad" }).ping, []);
});

test("normalizeVisitorHost keeps return ping and omits private route records", () => {
  const returnPing = [{ isp: "telecom", target: "1", sent: 3, received: 0, rtt_ms: null, time: "t1" }];
  const result = normalizeVisitorHost({
    id: "42",
    target: "203.0.113.10",
    name: "Public Node",
    status: [{ cpu: "5.5", mem: "40", upload: "0.5", download: "2", time: "t1" }],
    return_ping: returnPing,
    routes: [
      {
        isp: "telecom",
        route_hash: "hash-abc",
        hops: [{ hop: 1, ip: "192.168.1.1", hostname: "gw.lan", rtt_ms: "1.2 ms", asn: "AS4134", geo: "中国 广东", latency: 1.2 }],
        first_time: "2026-10-01T08:00:00Z",
        last_time: "2026-10-01T09:00:00Z",
      },
    ],
  });

  assert.deepEqual(result.status, [{ cpu: 5.5, mem: 40, upload: 0.5, download: 2, time: "t1" }]);
  assert.deepEqual(result.returnPing, returnPing);
  assert.equal(result.routes, undefined);
});

test("normalizeVisitorHost blanks id and target in visitor mode", () => {
  const result = normalizeVisitorHost({ id: "42", target: "203.0.113.10", name: "Public Node" });

  assert.equal(result.id, "");
  assert.equal(result.target, "");
});

test("normalizeRouteRecords preserves full hop shape with rtt_ms mapped to rttMs", () => {
  const [record] = normalizeRouteRecords([
    {
      isp: "unicom",
      target: "202.106.50.1",
      route_hash: "hash-1",
      hops: [
        { hop: "1", ip: "10.0.0.1", hostname: "gw.lan", rtt_ms: "0.8 ms", asn: "AS9800", geo: "中国 北京", latency: "0.8" },
        { hop: 2 },
      ],
      first_time: "2026-10-01T08:00:00Z",
      last_time: "2026-10-01T09:00:00Z",
    },
  ]);

  assert.equal(record.isp, "unicom");
  assert.equal(record.target, "202.106.50.1");
  assert.equal(record.routeHash, "hash-1");
  assert.equal(record.firstTime, "2026-10-01T08:00:00Z");
  assert.equal(record.lastTime, "2026-10-01T09:00:00Z");
  assert.deepEqual(record.hops, [
    { hop: 1, ip: "10.0.0.1", hostname: "gw.lan", rttMs: "0.8 ms", asn: "AS9800", geo: "中国 北京", latency: 0.8 },
    { hop: 2, ip: "", hostname: "", rttMs: "", asn: "", geo: "", latency: 0 },
  ]);
});

test("normalizeRouteRecords maps zero Go time and empty time to null", () => {
  const [zero] = normalizeRouteRecords([
    { isp: "telecom", hops: [], first_time: "0001-01-01T00:00:00Z", last_time: "0001-01-01T00:00:00Z" },
  ]);
  assert.equal(zero.firstTime, null);
  assert.equal(zero.lastTime, null);

  const [empty] = normalizeRouteRecords([{ isp: "mobile", first_time: "", last_time: undefined }]);
  assert.equal(empty.firstTime, null);
  assert.equal(empty.lastTime, null);
});

test("normalizeRouteRecords returns empty array for non-array input", () => {
  assert.deepEqual(normalizeRouteRecords(null), []);
  assert.deepEqual(normalizeRouteRecords(undefined), []);
  assert.deepEqual(normalizeRouteRecords("routes"), []);
  assert.deepEqual(normalizeRouteRecords({ isp: "telecom" }), []);
});

test("normalizeRouteRecords passes unknown isp through and defaults missing values", () => {
  const [record] = normalizeRouteRecords([{ isp: "edu", route_hash: "", hops: null }]);

  assert.equal(record.isp, "edu");
  assert.equal(record.routeHash, "");
  assert.deepEqual(record.hops, []);
  assert.equal(record.firstTime, null);
  assert.equal(record.lastTime, null);
});

test("mergeHostData carries status from the matching metrics entry", () => {
  const merged = mergeHostData(
    [{ id: "1", name: "Node A" }],
    [{
      id: "1",
      sent: "1024.5",
      recv: "1000",
      ping: [{ latency: "8.5", time: "t1" }],
      status: [{ cpu: "12.5", mem: "30", upload: "1.5", download: "10", time: "t1" }],
    }],
  );

  assert.equal(merged.length, 1);
  assert.equal(merged[0].name, "Node A");
  assert.equal(merged[0].sent, 1024.5);
  assert.equal(merged[0].recv, 1000);
  assert.deepEqual(merged[0].status, [{ cpu: 12.5, mem: 30, upload: 1.5, download: 10, time: "t1" }]);
  assert.deepEqual(merged[0].ping, [{ hostId: 0, latency: 8.5, time: "t1" }]);
});

test("mergeHostData falls back to empty status when no metrics entry matches", () => {
  const merged = mergeHostData(
    [{ id: "2", name: "Node B" }],
    [{ id: "1", status: [{ cpu: 1, mem: 2, upload: 3, download: 4, time: "t1" }] }],
  );

  assert.equal(merged.length, 1);
  assert.equal(merged[0].id, "2");
  assert.deepEqual(merged[0].status, []);
  assert.deepEqual(merged[0].ping, []);
  assert.equal(merged[0].sent, 0);
  assert.equal(merged[0].recv, 0);
  assert.deepEqual(mergeHostData(), []);
});

test("mergeHostData tolerates metrics and host entries without routes field", () => {
  const merged = mergeHostData(
    [{ id: "1", name: "Node A" }],
    [{ id: "1", status: [], ping: [] }],
  );

  assert.equal(merged.length, 1);
  assert.equal(merged[0].id, "1");
  assert.deepEqual(merged[0].status, []);
  assert.deepEqual(merged[0].ping, []);
});
