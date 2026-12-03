import assert from "node:assert/strict";
import test from "node:test";
import { readonly, ref } from "vue";
import { useWebSSH } from "../../composables/useWebSSH.js";
import { parseSSEStream } from "../webssh-stream.js";

test("WebSSH exposes the connected session and updates state on disconnect", (t) => {
  let socket;
  class FakeWebSocket {
    constructor() {
      socket = this;
    }

    send(message) {
      this.sent = message;
    }

    close() {
      this.onclose();
    }
  }

  const bindings = {
    ref,
    readonly,
    onUnmounted: () => {},
    useAppConfig: () => ({ backendWsUrl: "wss://example.test/api" }),
    useAuth: () => ({ token: ref("test-only") }),
    WebSocket: FakeWebSocket,
  };
  for (const [name, value] of Object.entries(bindings)) {
    const original = Object.getOwnPropertyDescriptor(globalThis, name);
    Object.defineProperty(globalThis, name, { value, configurable: true });
    t.after(() => {
      if (original) Object.defineProperty(globalThis, name, original);
      else delete globalThis[name];
    });
  }

  const terminal = useWebSSH();
  t.after(() => terminal.disconnect());
  terminal.connect("ssh.example.test", 22, "test", "test-only", "", 80, 24);
  assert.equal(terminal.status.value, "connecting");
  socket.onopen();
  assert.equal(JSON.parse(socket.sent).type, "connect");
  socket.onmessage({ data: '{"type":"connected","message":"session-1"}' });
  assert.equal(terminal.status.value, "connected");
  assert.equal(terminal.sshSessionId.value, "session-1");
  terminal.disconnect();
  assert.equal(terminal.status.value, "disconnected");
});

test("WebSSH chat reconstructs SSE frames and UTF-8 characters split across reads", async () => {
  const bytes = new TextEncoder().encode(
    'event: token\ndata: {"payload":{"text":"你好"}}\n\n' +
    'event: done\ndata: {"payload":{}}\n\n',
  );
  const stream = new ReadableStream({
    start(controller) {
      for (const byte of bytes) controller.enqueue(Uint8Array.of(byte));
      controller.close();
    },
  });
  const events = [];
  await parseSSEStream(stream.getReader(), (event, data) => events.push([event, data]));
  assert.deepEqual(events, [
    ["token", { payload: { text: "你好" } }],
    ["done", { payload: {} }],
  ]);
});
