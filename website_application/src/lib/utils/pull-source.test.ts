import { describe, expect, it } from "vitest";
import { pullSourcePlacementClass } from "./pull-source";

describe("pullSourcePlacementClass", () => {
  it.each([
    "rtsp://192.168.1.10/live",
    "https://10.0.0.5/live.m3u8",
    "srt://172.20.1.2:9000",
    "rist://[fd00::5]:8000",
    "tsudp://239.1.2.3:9000",
    "tsudp://203.0.113.5:9000",
    "TSUDP://video.example.net:9000",
    "srt://video.example.net:9000?mode=listener",
    "srt://video.example.net:9000/?latency=200&mode=server",
    "srt://video.example.net:9000?m%6Fde=%6cistener",
    "srt://video.example.net:9000?mode=caller&mode=listener",
    "srt://video.example.net:9000?mode=listener&mode=caller",
    "srt://video.example.net:9000?Mode=Listener",
    "srt://video.example.net:9000?mod%zz=listener",
    "srt://video.example.net:9000?mode",
    "srt://video.example.net:9000?adapter=10.0.0.1",
    "srt://a@:9000@video.example.net",
    "rist://@video.example.net:8000",
    "rist://video.example.net:1/@:5000",
    "rist://video.example.net:1#/@:5000",
  ])("requires explicit cluster pins for %s", (uri) => {
    expect(pullSourcePlacementClass(uri)).toBe("private");
  });

  it.each([
    "rtsp://camera.example.net/live",
    "https://cdn.example.net/live.m3u8",
    "srt://video.example.net:9000",
    "srt://a%40b@video.example.net:9000?mode=caller&latency=200",
    "srt://video.example.net:9000?streamid=mode%3Dlistener&passphrase=100%",
    "srt://video.example.net:9000?mode=default#mode=listener",
    "rist://video.example.net:8000?cname=a/@b",
    "dtsc://video.example.net:4200?mode=listener",
  ])("allows automatic placement for %s", (uri) => {
    expect(pullSourcePlacementClass(uri)).toBe("public");
  });
});
