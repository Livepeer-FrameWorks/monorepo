import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { MetaTrackManager } from "../src/core/MetaTrackManager";
import type { MetaTrackEvent } from "../src/types";

class MockWebSocket {
  static OPEN = 1;
  static instances: MockWebSocket[] = [];

  readyState = MockWebSocket.OPEN;
  onopen: (() => void) | null = null;
  onmessage: ((e: { data: string }) => void) | null = null;
  onclose: (() => void) | null = null;
  onerror: ((e: any) => void) | null = null;
  send = vi.fn();
  close = vi.fn(() => {
    this.onclose?.();
  });

  constructor(public url: string) {
    MockWebSocket.instances.push(this);
  }
}

describe("MetaTrackManager", () => {
  let originalWebSocket: typeof globalThis.WebSocket;

  beforeEach(() => {
    vi.useFakeTimers();
    vi.setSystemTime(0);
    originalWebSocket = globalThis.WebSocket;
    (globalThis as any).WebSocket = MockWebSocket;
    MockWebSocket.instances = [];
  });

  afterEach(() => {
    vi.useRealTimers();
    (globalThis as any).WebSocket = originalWebSocket;
    vi.restoreAllMocks();
  });

  it("uses defaults and builds websocket URL", () => {
    const manager = new MetaTrackManager({ mistBaseUrl: "https://mist.test", streamName: "abc" });

    expect((manager as any).bufferAhead).toBe(5);
    expect((manager as any).maxMessageAge).toBe(5);
    expect((manager as any).fastForwardInterval).toBe(5);

    expect((manager as any).buildWsUrl()).toBe("wss://mist.test/json_abc.js?rate=1");
  });

  it("carries the attach correlation parameter on the metadata socket", () => {
    const manager = new MetaTrackManager({
      mistBaseUrl: "https://mist.test",
      streamName: "live/name",
      sessionParam: { name: "fwsid", value: "attach-1" },
    });

    expect((manager as any).buildWsUrl()).toBe(
      "wss://mist.test/json_live%2Fname.js?rate=1&fwsid=attach-1"
    );
  });

  it("carries the playback credential on the metadata socket", () => {
    const manager = new MetaTrackManager({
      mistBaseUrl: "https://mist.test",
      streamName: "abc",
      sessionParam: { name: "fwsid", value: "attach-1" },
      authParam: { name: "fwjwt", value: "viewer.jwt.sig" },
    });

    expect((manager as any).buildWsUrl()).toBe(
      "wss://mist.test/json_abc.js?rate=1&fwsid=attach-1&fwjwt=viewer.jwt.sig"
    );
  });

  it("dispatches events to an all-tracks subscription", () => {
    const manager = new MetaTrackManager({ mistBaseUrl: "http://mist.test", streamName: "abc" });
    const callback = vi.fn();
    manager.subscribe("all", callback);

    (manager as any).handleMessage(JSON.stringify({ time: 0, track: 7, data: "plain cue" }));

    expect(callback).toHaveBeenCalledWith(
      expect.objectContaining({ trackId: "7", data: "plain cue" })
    );
  });

  it("does not call the same callback twice when subscribed directly and to all tracks", () => {
    const manager = new MetaTrackManager({ mistBaseUrl: "http://mist.test", streamName: "abc" });
    const callback = vi.fn();
    manager.subscribe("7", callback);
    manager.subscribe("all", callback);

    (manager as any).handleMessage(JSON.stringify({ time: 0, track: 7, data: "plain cue" }));

    expect(callback).toHaveBeenCalledTimes(1);
  });

  it("connects with debounce, sends tracks and seek", () => {
    const manager = new MetaTrackManager({ mistBaseUrl: "http://mist.test", streamName: "abc" });
    manager.subscribe("1", vi.fn());

    manager.connect();
    manager.connect();

    expect(MockWebSocket.instances).toHaveLength(0);
    vi.advanceTimersByTime(100);

    expect(MockWebSocket.instances).toHaveLength(1);
    const ws = MockWebSocket.instances[0];
    ws.onopen?.();

    expect(ws.send).toHaveBeenCalledTimes(2);
    const [tracks, seek] = ws.send.mock.calls.map((call) => JSON.parse(call[0]));
    expect(tracks).toEqual({ type: "tracks", meta: "1" });
    expect(seek).toEqual({ type: "seek", seek_time: 0, ff_to: 5000 });
  });

  it("can defer the initial socket seek until playback time is known", () => {
    const manager = new MetaTrackManager({
      mistBaseUrl: "http://mist.test",
      streamName: "abc",
      deferInitialSeekUntilPlaybackTime: true,
    });
    manager.subscribe("1", vi.fn());

    manager.connect();
    vi.advanceTimersByTime(100);

    const ws = MockWebSocket.instances[0];
    ws.onopen?.();

    expect(ws.send).toHaveBeenCalledTimes(1);
    expect(JSON.parse(ws.send.mock.calls[0][0])).toEqual({ type: "tracks", meta: "1" });

    manager.setPlaybackTime(12);

    expect(ws.send).toHaveBeenCalledTimes(2);
    expect(JSON.parse(ws.send.mock.calls[1][0])).toEqual({
      type: "seek",
      seek_time: 12000,
      ff_to: 17000,
    });

    manager.setPlaybackTime(13);
    expect(ws.send).toHaveBeenCalledTimes(2);
  });

  it("uses socket factory seam during connect", () => {
    const manager = new MetaTrackManager({ mistBaseUrl: "http://mist.test", streamName: "abc" });
    const factorySpy = vi.fn((url: string) => new MockWebSocket(url) as unknown as WebSocket);
    (manager as any).createSocket = factorySpy;

    manager.connect();
    vi.advanceTimersByTime(100);

    expect(factorySpy).toHaveBeenCalledTimes(1);
    expect(factorySpy).toHaveBeenCalledWith("ws://mist.test/json_abc.js?rate=1");
  });

  it("disconnect closes socket and clears timers", () => {
    const manager = new MetaTrackManager({ mistBaseUrl: "http://mist.test", streamName: "abc" });
    manager.connect();
    vi.advanceTimersByTime(100);

    const ws = MockWebSocket.instances[0];
    ws.onopen?.();

    manager.disconnect();
    expect(ws.close).toHaveBeenCalledTimes(1);
    expect(manager.getState()).toBe("disconnected");
  });

  it("updates subscriptions and sends track updates", () => {
    const manager = new MetaTrackManager({ mistBaseUrl: "http://mist.test", streamName: "abc" });
    const ws = new MockWebSocket("ws://mock");
    (manager as any).ws = ws as unknown as WebSocket;
    (manager as any).state = "connected";

    const cb = vi.fn();
    const unsub = manager.subscribe("2", cb);
    expect(ws.send).toHaveBeenCalledWith(JSON.stringify({ type: "tracks", meta: "2" }));

    unsub();
    expect(ws.send).toHaveBeenCalledWith(JSON.stringify({ type: "tracks", meta: "" }));
  });

  it("buffers subtitle events and dispatches when due", () => {
    const manager = new MetaTrackManager({ mistBaseUrl: "http://mist.test", streamName: "abc" });
    const cb = vi.fn();
    manager.subscribe("1", cb);

    (manager as any).handleMessage(
      JSON.stringify({ time: 1000, track: 1, data: { text: "Hello", startTime: 1 } })
    );

    expect(cb).not.toHaveBeenCalled();

    manager.setPlaybackTime(1);
    expect(cb).toHaveBeenCalledWith(
      expect.objectContaining({ type: "subtitle", trackId: "1", timestamp: 1000 })
    );
  });

  it("treats a null cue duration as absent", () => {
    const manager = new MetaTrackManager({ mistBaseUrl: "http://mist.test", streamName: "abc" });
    const event = (manager as any).parseMetaTrackEvent({
      time: 1000,
      track: 7,
      data: { text: "Hello" },
      duration: null,
    });

    expect(event.durationMs).toBeUndefined();
  });

  it("dispatches non-timed events after playback time advances past them", () => {
    const manager = new MetaTrackManager({ mistBaseUrl: "http://mist.test", streamName: "abc" });
    const cb = vi.fn();
    manager.subscribe("1", cb);

    (manager as any).handleMessage(
      JSON.stringify({ time: 2000, track: 1, data: { key: "score", value: 1 } })
    );

    // All timed events are now buffered (upstream parity), so advance playback time
    expect(cb).not.toHaveBeenCalled();
    manager.setPlaybackTime(2);
    expect(cb).toHaveBeenCalledWith(
      expect.objectContaining({ type: "score", trackId: "1", timestamp: 2000 })
    );
  });

  it("handles on_time, seek and live control messages", () => {
    const manager = new MetaTrackManager({ mistBaseUrl: "http://mist.test", streamName: "abc" });
    const ws = new MockWebSocket("ws://mock");
    (manager as any).ws = ws as unknown as WebSocket;
    (manager as any).state = "connected";

    (manager as any).handleMessage(JSON.stringify({ type: "on_time", data: { current: 40000 } }));
    expect(ws.send).toHaveBeenCalledWith(JSON.stringify({ type: "hold" }));

    (manager as any).addToTimedBuffer({
      type: "subtitle",
      timestamp: 1000,
      trackId: "1",
      data: {},
    } as MetaTrackEvent);

    expect((manager as any).timedEventBuffer.size).toBe(1);
    (manager as any).handleMessage(JSON.stringify({ type: "seek" }));
    expect((manager as any).timedEventBuffer.size).toBe(0);

    // Some MistServer builds emit {type:"live"} status messages.
    // They should be treated as benign (no warning/no state mutation).
    (manager as any).handleMessage(JSON.stringify({ type: "live" }));
    expect((manager as any).timedEventBuffer.size).toBe(0);
  });

  it("detects event types", () => {
    const manager = new MetaTrackManager({ mistBaseUrl: "http://mist.test", streamName: "abc" });

    expect((manager as any).detectEventType({ text: "hi", startTime: 1 })).toBe("subtitle");
    expect((manager as any).detectEventType({ key: "k", value: 2 })).toBe("score");
    expect((manager as any).detectEventType({ title: "Chap", startTime: 1 })).toBe("chapter");
    expect((manager as any).detectEventType({ name: "evt" })).toBe("event");
    expect((manager as any).detectEventType(123)).toBe("unknown");
  });

  it("manages timed buffer and fast-forward", () => {
    const manager = new MetaTrackManager({ mistBaseUrl: "http://mist.test", streamName: "abc" });
    const ws = new MockWebSocket("ws://mock");
    (manager as any).ws = ws as unknown as WebSocket;
    (manager as any).state = "connected";

    (manager as any).addToTimedBuffer({
      type: "subtitle",
      timestamp: 5000,
      trackId: "1",
      data: {},
    } as MetaTrackEvent);

    (manager as any).addToTimedBuffer({
      type: "subtitle",
      timestamp: 2000,
      trackId: "1",
      data: {},
    } as MetaTrackEvent);

    expect(manager.needsMoreData("1")).toBe(false);
    manager.setPlaybackTime(1);
    expect(manager.needsMoreData("1")).toBe(true);

    vi.setSystemTime(6000);
    manager.fastForward();
    expect(ws.send).toHaveBeenCalledWith(JSON.stringify({ type: "fast_forward", ff_to: 6000 }));

    vi.setSystemTime(7000);
    manager.fastForward();
    expect(ws.send).toHaveBeenCalledTimes(1);
  });

  describe("getServerSeekableRange", () => {
    const onTime = (begin: unknown, end: unknown) =>
      JSON.stringify({ type: "on_time", data: { begin, end, current: 1 } });

    it("returns null before any on_time", () => {
      const manager = new MetaTrackManager({ mistBaseUrl: "http://mist.test", streamName: "abc" });
      expect(manager.getServerSeekableRange()).toBeNull();
    });

    it("stores the absolute window from a valid on_time", () => {
      const manager = new MetaTrackManager({ mistBaseUrl: "http://mist.test", streamName: "abc" });
      (manager as any).handleMessage(onTime(1_950_000, 2_000_000));
      expect(manager.getServerSeekableRange()).toEqual({ start: 1_950_000, end: 2_000_000 });
    });

    it("ignores on_time when end <= begin", () => {
      const manager = new MetaTrackManager({ mistBaseUrl: "http://mist.test", streamName: "abc" });
      (manager as any).handleMessage(onTime(2_000_000, 2_000_000));
      expect(manager.getServerSeekableRange()).toBeNull();
    });

    it("ignores on_time with missing or non-finite bounds", () => {
      const manager = new MetaTrackManager({ mistBaseUrl: "http://mist.test", streamName: "abc" });
      (manager as any).handleMessage(JSON.stringify({ type: "on_time", data: { current: 1 } }));
      (manager as any).handleMessage(onTime(Infinity, 2_000_000));
      (manager as any).handleMessage(onTime("nope", 2_000_000));
      expect(manager.getServerSeekableRange()).toBeNull();
    });

    it("clears the range on socket close", () => {
      const manager = new MetaTrackManager({ mistBaseUrl: "http://mist.test", streamName: "abc" });
      const ws = new MockWebSocket("ws://active");
      (manager as any).ws = ws as unknown as WebSocket;
      (manager as any).connectionId = 1;
      (manager as any).handleMessage(onTime(1_950_000, 2_000_000));
      (manager as any).state = "disconnected";
      (manager as any).handleSocketClose(ws, 1);
      expect(manager.getServerSeekableRange()).toBeNull();
    });

    it("ignores late on_time from a superseded socket", () => {
      const manager = new MetaTrackManager({ mistBaseUrl: "http://mist.test", streamName: "abc" });
      const active = new MockWebSocket("ws://active");
      const stale = new MockWebSocket("ws://stale");
      (manager as any).ws = active as unknown as WebSocket;
      (manager as any).connectionId = 2;

      (manager as any).handleSocketMessage(onTime(1_950_000, 2_000_000), active, 2);
      expect(manager.getServerSeekableRange()).toEqual({ start: 1_950_000, end: 2_000_000 });

      (manager as any).handleSocketMessage(onTime(5_000_000, 6_000_000), stale, 1);
      (manager as any).handleSocketMessage(onTime(7_000_000, 8_000_000), stale, 2);
      expect(manager.getServerSeekableRange()).toEqual({ start: 1_950_000, end: 2_000_000 });
    });

    it("ignores a close from a superseded socket", () => {
      const manager = new MetaTrackManager({ mistBaseUrl: "http://mist.test", streamName: "abc" });
      const active = new MockWebSocket("ws://active");
      const stale = new MockWebSocket("ws://stale");
      (manager as any).ws = active as unknown as WebSocket;
      (manager as any).connectionId = 2;
      (manager as any).state = "connected";

      (manager as any).handleSocketMessage(onTime(1_950_000, 2_000_000), active, 2);
      (manager as any).handleSocketClose(stale, 1);
      (manager as any).handleSocketClose(stale, 2);

      expect((manager as any).ws).toBe(active);
      expect(manager.getState()).toBe("connected");
      expect(manager.getServerSeekableRange()).toEqual({ start: 1_950_000, end: 2_000_000 });
    });

    it("does not let a stale open close the active socket", () => {
      const manager = new MetaTrackManager({ mistBaseUrl: "http://mist.test", streamName: "abc" });
      const active = new MockWebSocket("ws://active");
      const stale = new MockWebSocket("ws://stale");
      (manager as any).ws = active as unknown as WebSocket;
      (manager as any).connectionId = 2;

      (manager as any).handleSocketOpen(stale, 1);

      expect(stale.close).toHaveBeenCalledTimes(1);
      expect(active.close).not.toHaveBeenCalled();
      expect((manager as any).ws).toBe(active);
    });
  });

  it("reconnects with backoff after close", () => {
    const manager = new MetaTrackManager({ mistBaseUrl: "http://mist.test", streamName: "abc" });
    manager.connect();
    vi.advanceTimersByTime(100);

    const ws = MockWebSocket.instances[0];
    ws.onopen?.();

    ws.onclose?.();
    expect(manager.getState()).toBe("reconnecting");

    vi.advanceTimersByTime(1100);
    expect(MockWebSocket.instances.length).toBe(2);
  });

  it("preserves transport cue duration for subtitle rendering", () => {
    const manager = new MetaTrackManager({ mistBaseUrl: "http://mist.test", streamName: "abc" });
    const event = (manager as any).parseMetaTrackEvent({
      track: 7,
      time: 1_000,
      duration: 750,
      data: "Hello",
    });
    expect(event).toMatchObject({ trackId: "7", timestamp: 1_000, durationMs: 750 });
  });
});
