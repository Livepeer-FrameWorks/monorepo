#!/usr/bin/env python3
"""Post-run invariant sweep for the stack suite (scripts/stack/sweep.sh).

Scenarios assert what they set out to test; this sweep asserts generic
properties of every entity the run created, whichever scenario created it:

  analytics  every stream that went live and ended has its stream_end event and
             a stream_sessions_final row; no analytics table holds a duplicate
             row of the run's streams; an ended stream's stream_runtime_5m
             runtime equals its final sessions' duration
  api        every VOD, DVR chapter VOD, clip and stream resolves through its
             type query and node(id) by the id the API returned for it
  artifacts  every artifact reaches its ready state; a thumbnail sprite covers
             the whole asset; renditions exist where processing requested them;
             no edge keeps a file of an artifact the run deleted (media,
             sidecars, relay caches under vod/, clips/, upload/, DVR trees)
  dvr        each recording's chapters cover the recorded range contiguously
             and none failed; every segment the reclaim sweep deleted lies in
             the finalized artifact of the chapter that owns it; every ended
             recording's status agrees with the media its segment ledger and
             chapters hold, and no segment stays unstored on a connected node;
             no recording or chapter would go before the customer chose
  doctor     the operator CLI's cluster doctor reports no unexplained FAIL; when
             a Kafka controller restarted inside the doctor's quorum window,
             every Kafka KRaft quorum check ran and passed
  host       no container restarted or was OOM-killed, no core dump, no
             wildcard listener outside an edge's public set
  lifecycle  no billing or account lifecycle alert would fire on the Purser and
             Commodore /metrics at the end of the run (on staging the doctor's
             account_recovery check reads the same state)

Subcommands:
  run ...          collect from the API, ClickHouse, Postgres and Docker, check
  vtt <s> <file>   sprite coverage of a WebVTT file for an asset of <s> seconds
  chapters <file>  chapter coverage of {"recording":{...},"chapters":[...]}
  lookups <file>   chapter lookups of {"lookups":[{"listed":{...},"fetched":{...},"error":null}]}
  analytics <file> stream completeness of {"events":[...],"finals":[...],"sessions":[...]}
  runtime <file>   runtime ledger of {"finals":[...],"runtime":{...},"processed_ms":N,"live":[...]}
  doctor <file>    FAIL lines of a doctor log not explained by the allowlist
  kafka-restarts <file> <restarts> --now N --window S
                   the doctor log's Kafka quorum checks after the controller
                   restarts (target, unit, start epoch per TSV row) in the window
  renditions <file> owed renditions of {"processes":[...],"tracks":[...]}
  listeners <file> wildcard listeners of {"proc":{...},"public":{...},"owners":{...}}
  edge-listeners <container>  the same, read from a running stack edge container
  privileges <file> edge process privileges of the EDGE_PRIVILEGES_SH output in <file>
  edge-privileges <container>  the same, read from a running stack edge container
  leftovers <file> edge files of deleted artifacts in {"deleted":[...],"edges":{...}}
  reclaimed <file> reclaimed segments whose copies remain or whose chapter artifact lacks them in {"segments":[...]}
  recordings <file> status/media disagreements of {"nowMs":N,"recordings":[...]}
  retention <file> recordings kept shorter than chosen of {"recordings":[...]}
  lifecycle <file> lifecycle alerts of {"first":[exposition...],"last":[exposition...]}
  lifecycle-rules <file>  LIFECYCLE_ALERTS against the alert rule file

Every check prints PASS/FAIL/ALLOW lines naming the entity and the scenario
that created it. A scenario that produces a failure state on purpose declares
it with sweep_allow (scripts/stack/lib.sh): one invariant, one exact entity, a
regex over the failure detail, and the reason. An allowlist entry that matched
nothing is reported, so a stale one does not linger.
"""
import argparse
import base64
import json
import os
import re
import statistics
import subprocess
import sys
import time
import urllib.error
import urllib.parse
import urllib.request

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import owners  # noqa: E402  scripts/stack/owners.py, beside this file

# ---- pure evaluators (unit-tested by scripts/stack/test_sweep.sh) ------------

CUE_RE = re.compile(r"((?:\d+:)?\d{1,2}:\d{2}\.\d{1,3})\s*-->\s*((?:\d+:)?\d{1,2}:\d{2}\.\d{1,3})")


def vtt_seconds(stamp):
    parts = stamp.split(":")
    total = 0.0
    for part in parts:
        total = total * 60 + float(part)
    return total


def vtt_cues(text):
    return [(vtt_seconds(a), vtt_seconds(b)) for a, b in CUE_RE.findall(text)]


def vtt_violations(text, duration):
    """Sprite coverage problems of a thumbnail VTT for an asset of `duration`
    seconds: the first cue must start within one interval of 0, the last must
    end within one interval of the duration, and no two consecutive cues may be
    more than two intervals apart. The interval is the median cue spacing."""
    cues = sorted(vtt_cues(text))
    if not cues:
        return ["sprite VTT has no cues"]
    starts = [s for s, _ in cues]
    spacing = [b - a for a, b in zip(starts, starts[1:]) if b > a]
    interval = statistics.median(spacing) if spacing else max(cues[0][1] - cues[0][0], 0.001)
    tolerance = interval + 0.5
    out = []
    first, last_end = starts[0], max(e for _, e in cues)
    summary = f"{len(cues)} cues every {interval:.1f}s, {first:.1f}s..{last_end:.1f}s of {duration:.1f}s"
    if first > tolerance:
        out.append(f"first cue starts at {first:.1f}s, not ~0 ({summary})")
    if duration > 0 and last_end < duration - tolerance:
        out.append(f"last cue ends at {last_end:.1f}s, short of the {duration:.1f}s duration ({summary})")
    for (a, _), (b, _) in zip(cues, cues[1:]):
        if b - a > 2 * interval + 0.5:
            out.append(f"{b - a:.1f}s hole between cues at {a:.1f}s and {b:.1f}s ({summary})")
            break
    return out


TERMINAL_CHAPTER_OK = {"FINALIZED", "FROZEN", "RECLAIMED"}


def chapter_violations(recording, chapters, end_slack_ms=60000, start_slack_ms=5000):
    """Coverage problems of one ended recording's chapters. recording carries
    startMs/endMs of the recorded range (0 when unknown); chapters carry
    startMs/endMs/state/hasGaps/segmentCount/lastFailureReason/playbackId."""
    out = []
    ordered = sorted(chapters, key=lambda c: c.get("startMs") or 0)
    if not ordered:
        return ["recording has no chapters"]
    for c in ordered:
        state = c.get("state") or "?"
        where = f"chapter {str(c.get('chapterId', '?'))[:12]} [{fmt_ms(c.get('startMs'))}..{fmt_ms(c.get('endMs'))})"
        if state.startswith("FAILED"):
            reason = c.get("lastFailureReason") or ""
            out.append(f"{where} {state}: {reason} (segments={c.get('segmentCount')})")
        elif state not in TERMINAL_CHAPTER_OK:
            out.append(f"{where} still {state}")
        elif not c.get("playbackId"):
            out.append(f"{where} {state} without a playback id")
        if c.get("hasGaps"):
            out.append(f"{where} has gaps")
    for a, b in zip(ordered, ordered[1:]):
        if (b.get("startMs") or 0) != (a.get("endMs") or 0):
            delta = (b.get("startMs") or 0) - (a.get("endMs") or 0)
            kind = "gap" if delta > 0 else "overlap"
            out.append(f"{kind} of {abs(delta) / 1000:.1f}s between chapters ending {fmt_ms(a.get('endMs'))} and starting {fmt_ms(b.get('startMs'))}")
    start, end = recording.get("startMs") or 0, recording.get("endMs") or 0
    if start and abs((ordered[0].get("startMs") or 0) - start) > start_slack_ms:
        out.append(f"first chapter starts at {fmt_ms(ordered[0].get('startMs'))}, the recording at {fmt_ms(start)}")
    if end and (ordered[-1].get("endMs") or 0) < end - end_slack_ms:
        out.append(f"last chapter ends at {fmt_ms(ordered[-1].get('endMs'))}, the recording at {fmt_ms(end)}")
    return out


def empty_listed_range(chapter):
    """A chapter whose listed end is at or before its start: the fetch refuses
    that range, so the list itself is wrong."""
    start, end = chapter.get("startMs"), chapter.get("endMs")
    return start is not None and end is not None and end <= start


def chapter_lookup_violations(lookups):
    """A listed chapter is fetched with the range its list reports. lookups
    carry the listed chapter, the fetched one (None when the API had none)
    and the API error, if any. A missed lookup may carry "relisted", the
    chapter as a second list showed it (None when no longer listed); the miss
    counts only while the chapter is still listed with the same range."""
    out = []
    for lookup in lookups:
        listed, fetched = lookup["listed"], lookup.get("fetched")
        where = f"chapter {str(listed.get('chapterId', '?'))[:12]} [{fmt_ms(listed.get('startMs'))}..{fmt_ms(listed.get('endMs'))})"
        if empty_listed_range(listed):
            out.append(f"{where} is listed with an empty range")
            continue
        missed = bool(lookup.get("error")) or not fetched
        if missed and "relisted" in lookup:
            again = lookup["relisted"]
            if again is None or (again.get("startMs"), again.get("endMs")) != (listed.get("startMs"), listed.get("endMs")):
                continue
        if lookup.get("error"):
            out.append(f"{where} cannot be fetched with its listed range: {lookup['error']}")
        elif not fetched:
            out.append(f"{where} cannot be fetched with its listed range: the API has no such chapter")
        elif fetched.get("chapterId") != listed.get("chapterId"):
            out.append(f"{where} fetched with its listed range is chapter {str(fetched.get('chapterId', '?'))[:12]}")
    return out


def fmt_ms(ms):
    if not ms:
        return "?"
    return time.strftime("%H:%M:%S", time.gmtime(ms / 1000))


def bare_name(name):
    return name[5:] if name.startswith("live+") else name


def analytics_violations(events, finals, sessions):
    """Per stream that went live and ended: a stream_end at or after its last
    stream_start, and a stream_sessions_final row ending at or after it.

    events:   [{"stream":uuid,"name":internal,"type":"stream_start"|"stream_end","ts":epoch}]
    finals:   [{"stream":uuid,"started_ms":int,"ended_ms":int}]
    sessions: Foghorn ingest generations [{"name":internal,"started":epoch,"ended":epoch|0}],
              or None when Foghorn's database is not readable. A stream whose
              generation is still open has not ended; one Foghorn admitted with
              no stream_start in ClickHouse is missing its start.
    Returns {stream key: [violation, ...]}."""
    by_stream = {}
    names = {}
    for e in events:
        s = by_stream.setdefault(e["stream"], {"start": [], "end": []})
        s["start" if e["type"] == "stream_start" else "end"].append(e["ts"])
        names[bare_name(e.get("name") or "")] = e["stream"]
    final_ends = {}
    for f in finals:
        final_ends.setdefault(f["stream"], []).append(f["ended_ms"])
    open_names, admitted = set(), {}
    for g in sessions or []:
        n = bare_name(g["name"])
        admitted.setdefault(n, []).append(g)
        if not g.get("ended"):
            open_names.add(n)
    out = {}
    for name, gens in admitted.items():
        if name not in names and name not in open_names:
            out[name] = [f"Foghorn admitted {len(gens)} generation(s) since the run started, ClickHouse has no stream_start"]
    stream_names = {v: k for k, v in names.items()}
    for stream, s in by_stream.items():
        if stream_names.get(stream) in open_names:
            continue
        if not s["start"]:
            continue
        last_start = max(s["start"])
        problems = []
        if not any(t >= last_start for t in s["end"]):
            problems.append(f"no stream_end after its last stream_start at {fmt_ms(last_start * 1000)} "
                            f"({len(s['start'])} start(s), {len(s['end'])} end(s))")
        if not any(t >= last_start * 1000 - 1000 for t in final_ends.get(stream, [])):
            problems.append(f"no stream_sessions_final row ending after {fmt_ms(last_start * 1000)} "
                            f"({len(final_ends.get(stream, []))} row(s))")
        if problems:
            out[stream] = problems
    return out


def runtime_violations(finals, runtime, processed_ms, live):
    """Per ended stream whose final sessions the stream_runtime_5m rebuild has
    processed: the ledger's runtime equals the sessions' summed duration. Each
    5-minute window floors its seconds, so the ledger may fall short by one
    second per window; it may never exceed the sessions.

    finals:       [{"stream":uuid,"started_ms":int,"ended_ms":int,"projected_ms":int}]
    runtime:      {stream: {"seconds":int,"windows":int,"keys":int}} from stream_runtime_5m_v
    processed_ms: the stream_runtime_5m rebuild cursor
    live:         streams stream_state_current holds live, whose open session is
                  in the ledger without a final row
    Returns ({stream: [violation, ...]}, number of streams judged)."""
    by_stream = {}
    for f in finals:
        by_stream.setdefault(f["stream"], []).append(f)
    out, judged = {}, 0
    for stream, sessions in sorted(by_stream.items()):
        if stream in live or any(f["projected_ms"] >= processed_ms for f in sessions):
            continue
        judged += 1
        want = sum(max(0, f["ended_ms"] - f["started_ms"]) for f in sessions) // 1000
        got = runtime.get(stream, {"seconds": 0, "windows": 0, "keys": 0})
        if got["seconds"] > want + 1 or got["seconds"] < want - got["windows"] - 1:
            out[stream] = [f"stream_runtime_5m_v holds {got['seconds']}s under {got['keys']} session key(s), "
                           f"its {len(sessions)} final session(s) ran {want}s"]
    return out, judged


DOCTOR_FAIL_RE = re.compile(r"^\s*(?:\[FAIL\]|✗)\s*(.*?)\s*$")


KILL_FINDING_RE = re.compile(
    r"^(\S+): (\S+): failed (\d+) time\(s\) \(signal x(\d+)\)(?:, restarted automatically (\d+) time\(s\))?$")


def caused_crashes(detail, kills):
    """Whether every finding of a doctor "Host crashes" line is a SIGKILL the
    run itself sent. kills: {(host, unit): count} of the doctor's window. A
    unit may have failed by a signal, and restarted, as often as it was killed;
    any other failure, a core dump or an OOM kill is a crash of its own."""
    m = re.match(r"^Host crashes\s*: \d+ finding\(s\) since [^:]*: (.*)$", detail)
    if not m:
        return False
    for finding in m.group(1).split("; "):
        f = KILL_FINDING_RE.match(finding)
        if not f or f[3] != f[4]:
            return False
        if max(int(f[3]), int(f[5] or 0)) > kills.get((f[1], f[2]), 0):
            return False
    return True


def doctor_failures(text, allow, kills=None):
    """FAIL lines of a cluster doctor log, each with the allowlist reason that
    explains it (None when nothing does). allow: [(regex, reason)]. The summary
    line ("... [FAIL] n/m healthy") is the count of the others, not a check."""
    out = []
    for line in text.splitlines():
        m = DOCTOR_FAIL_RE.match(line)
        if not m or re.match(r"^\d+/\d+ healthy$", m.group(1)):
            continue
        if re.search(r"\[FAIL\]\s*\d+/\d+ healthy", line):
            continue
        detail = m.group(1)
        reason = next((r for rx, r in allow if re.search(rx, detail)), None)
        if reason is None and kills and caused_crashes(detail, kills):
            reason = "a scenario of this run killed it"
        out.append((detail, reason))
    return out


DOCTOR_KAFKA_QUORUM_RE = re.compile(r"^\s*\[(OK|WARN|FAIL)\]\s*(Kafka KRaft quorum.*?)\s*$")


def kafka_restart_problems(text, restarts, now, window):
    """Problems of the doctor's Kafka KRaft quorum checks when a controller
    restarted inside the doctor's lookback window: a planned restart hands
    leadership over, so every quorum check must have run and passed. restarts:
    [(target, unit, started epoch)]. Returns (problems, restarted in window)."""
    recent = [(t, u, s) for t, u, s in restarts if now - s <= window]
    if not recent:
        return [], []
    checks = [m.groups() for m in map(DOCTOR_KAFKA_QUORUM_RE.match, text.splitlines()) if m]
    names = ", ".join(f"{u} on {t} at {time.strftime('%H:%M:%SZ', time.gmtime(s))}" for t, u, s in recent)
    if not checks:
        return [f"{names} restarted in the doctor's window, but the doctor ran no Kafka KRaft quorum check"], recent
    return [f"{detail} [{state}] after {names} restarted" for state, detail in checks if state != "OK"], recent


# The billing and account lifecycle alerts of pkg/grafana/rules/frameworks.yml
# as (alert, gauge, threshold, label the rule groups by, read-failure counter).
# A gauge above its threshold or a counter that rose by more than one fires the
# alert; "lifecycle-rules" checks this table against the rule file.
LIFECYCLE_ALERTS = [
    ("CommodoreAccountIngestRevocationStuck", "commodore_account_ingest_stop_oldest_pending_seconds", 300, "cell", None),
    ("CommodoreTenantAccountClosureStuck", "commodore_tenant_account_closure_repeatedly_failed_items", 0, None,
     "commodore_tenant_account_closure_read_failures_total"),
    ("CommodoreTenantErasureStalled", "commodore_tenant_erasures_stalled_items", 0, None,
     "commodore_tenant_erasure_read_failures_total"),
    ("CommodoreTenantSuspensionSyncStuck", "commodore_tenant_suspension_sync_repeatedly_failed_items", 0, None,
     "commodore_tenant_suspension_sync_read_failures_total"),
    ("PurserProviderWebhookInboxStuck", "purser_provider_webhook_inbox_repeatedly_failed_items", 0, None,
     "purser_provider_webhook_inbox_read_failures_total"),
    ("PurserTierDowngradeHeld", "purser_tier_downgrades_held_items", 0, None,
     "purser_tier_downgrades_held_read_failures_total"),
    ("PurserFreeFallbackStuck", "purser_free_fallback_repeatedly_failed_items", 0, "stage",
     "purser_free_fallback_read_failures_total"),
    ("PurserOperatorGrantExpiryStuck", "purser_operator_grant_expiry_repeatedly_failed_items", 0, None,
     "purser_operator_grant_expiry_read_failures_total"),
    ("PurserOperatorGrantNoticeStuck", "purser_operator_grant_notice_repeatedly_failed_items", 0, None,
     "purser_operator_grant_notice_read_failures_total"),
]

METRIC_LINE_RE = re.compile(r"^([a-zA-Z_:][a-zA-Z0-9_:]*)(?:\{(.*)\})?\s+(\S+)")
METRIC_LABEL_RE = re.compile(r'([a-zA-Z_][a-zA-Z0-9_]*)="((?:[^"\\]|\\.)*)"')


def parse_metrics(text):
    """{(name, ((label, value), ...)): value} of a Prometheus text exposition."""
    out = {}
    for line in (text or "").splitlines():
        if not line or line.startswith("#"):
            continue
        m = METRIC_LINE_RE.match(line)
        if not m:
            continue
        try:
            value = float(m.group(3))
        except ValueError:
            continue
        labels = tuple(sorted(METRIC_LABEL_RE.findall(m.group(2) or "")))
        out[(m.group(1), labels)] = value
    return out


def lifecycle_alert_problems(first, last):
    """{alert: [problem]} for the lifecycle alerts the scraped state would fire.
    first and last are each replica's exposition at the sweep's start and end;
    a gauge is judged on the last scrape, as the rule's max over replicas, and a
    read-failure counter on its rise between the two (a restart resets it)."""
    before = [parse_metrics(t) for t in first]
    after = [parse_metrics(t) for t in last]
    problems = {}
    for alert, gauge, threshold, by, counter in LIFECYCLE_ALERTS:
        worst = {}
        for metrics in after:
            for (name, labels), value in metrics.items():
                if name != gauge:
                    continue
                group = dict(labels).get(by, "") if by else ""
                worst[group] = max(worst.get(group, value), value)
        for group, value in sorted(worst.items()):
            if value > threshold:
                where = f"{{{by}={group}}}" if by else ""
                problems.setdefault(alert, []).append(f"{gauge}{where} = {value:g} (fires above {threshold})")
        if counter:
            for i, metrics in enumerate(after):
                end = sum(v for (name, _), v in metrics.items() if name == counter)
                start = sum(v for (name, _), v in (before[i] if i < len(before) else {}).items() if name == counter)
                rise = end - start if end >= start else end
                if rise > 1:
                    problems.setdefault(alert, []).append(f"{counter} rose by {rise:g} on replica {i + 1}")
    return problems


def lifecycle_rule_drift(rules_text):
    """Entries of LIFECYCLE_ALERTS whose rule in the rule file does not compare
    the same gauge with the same threshold and grouping."""
    drift = []
    for alert, gauge, threshold, by, counter in LIFECYCLE_ALERTS:
        m = re.search(r"- alert: " + re.escape(alert) + r"\s*\n\s*expr: (.*)", rules_text)
        if not m:
            drift.append(f"{alert}: not in the rule file")
            continue
        expr = m.group(1)
        grouped = f"max by ({by}) ({gauge})" if by else f"max({gauge})"
        if f"{grouped} > {threshold}" not in expr:
            drift.append(f"{alert}: rule {expr!r} does not fire on {grouped} > {threshold}")
        if counter and f"increase({counter}[2m])) > 1" not in expr:
            drift.append(f"{alert}: rule {expr!r} does not fire on a rise of {counter}")
    return drift


TENANT_CONFLICT_DROP = re.compile(r"Dropping (.+?): asserted tenant conflicts with resolved (?:stream|resource) owner")


def tenant_conflict_drops(log_text):
    """Foghorn's tenant-conflict trigger drops in a log, counted per trigger
    kind. Every node and edge on the stack is the stack's own, so a drop means
    a trigger named the wrong tenant, and the usage or lifecycle it carried is
    lost."""
    counts = {}
    for m in TENANT_CONFLICT_DROP.finditer(log_text):
        counts[m.group(1)] = counts.get(m.group(1), 0) + 1
    return [f"dropped {n} {kind} event(s): asserted tenant conflicts with the resolved owner"
            for kind, n in sorted(counts.items())]


def parse_proc_net(text, proto):
    """Listening sockets of a /proc/net/{tcp,tcp6,udp,udp6} table as
    (proto, address, port, inode). TCP listens in state 0A; a bound UDP socket
    with no remote end is a listener (a connected one is not)."""
    out = []
    for line in text.splitlines()[1:]:
        f = line.split()
        if len(f) < 4:
            continue
        local, remote, state = f[1], f[2], f[3]
        if proto == "tcp" and state != "0A":
            continue
        if proto == "udp" and not remote.endswith(":0000"):
            continue
        addr, port = local.split(":")
        out.append((proto, addr, int(port, 16), f[9] if len(f) > 9 else ""))
    return out


WILDCARD_ADDRS = {"00000000", "00000000000000000000000000000000", "0000000000000000FFFF000000000000"}

# socket_owners' shell: "<socket inode>\t<pid>\t<comm>\t<1 when an argument is
# a whip:// or whips:// target>" per socket descriptor of every process whose
# /proc/<pid>/fd the caller may read. Mist starts a push out with its target as
# an argument.
SOCKET_OWNERS_SH = r"""for p in /proc/[0-9]*; do
  c=$(cat "$p/comm" 2>/dev/null) || continue
  w=0
  tr '\0' '\n' <"$p/cmdline" 2>/dev/null | grep -Eq '^whips?://' && w=1
  for f in "$p"/fd/*; do
    l=$(readlink "$f" 2>/dev/null) || continue
    case "$l" in "socket:["*"]") i=${l#socket:[}; printf '%s\t%s\t%s\t%s\n' "${i%]}" "${p#/proc/}" "$c" "$w" ;; esac
  done
done; true"""


# EDGE_PRIVILEGES_SH prints "caddy <gid>", then per process "<pid>\t<comm>\t
# <uid>\t<uid owning its environ>\t<supplementary gids>".
EDGE_PRIVILEGES_SH = r"""echo "caddy $(getent group caddy | cut -d: -f3)"
for p in /proc/[0-9]*; do
  c=$(cat "$p/comm" 2>/dev/null) || continue
  u=$(awk '/^Uid:/ {print $2}' "$p/status" 2>/dev/null)
  g=$(awk '/^Groups:/ {$1=""; print}' "$p/status" 2>/dev/null | xargs)
  o=$(stat -c %u "$p/environ" 2>/dev/null)
  printf '%s\t%s\t%s\t%s\t%s\n' "${p#/proc/}" "$c" "$u" "$o" "$g"
done; true"""


def edge_privilege_problems_from(text):
    """Edge processes holding more than their part needs, from EDGE_PRIVILEGES_SH
    output. MistServer shares Helmsman's account: a Mist process must not hold
    the caddy group, which opens Caddy's admin socket and the TLS keys, and a
    non-root Helmsman must not be dumpable, or Mist processes read its
    environment and memory through /proc."""
    caddy = ""
    problems = []
    for line in (text or "").splitlines():
        if line.startswith("caddy "):
            caddy = line.split(" ", 1)[1].strip()
            continue
        f = line.split("\t")
        if len(f) != 5:
            continue
        pid, comm, uid, environ_owner, groups = f
        if comm.startswith("Mist") and caddy and caddy in groups.split():
            problems.append(f"{comm} (pid {pid}) holds the caddy group {caddy}")
        if comm == "helmsman" and uid not in ("", "0") and environ_owner == uid:
            problems.append(f"helmsman (pid {pid}) is dumpable: its account reads its environment")
    return problems


def edge_privilege_problems(cid):
    """edge_privilege_problems_from for a running edge container, read as root."""
    return edge_privilege_problems_from(docker("exec", cid, "sh", "-c", EDGE_PRIVILEGES_SH))


def parse_socket_owners(text):
    """SOCKET_OWNERS_SH output as {inode: {"comm": name, "whip": bool}}."""
    owners = {}
    for line in (text or "").splitlines():
        f = line.split("\t")
        if len(f) == 4 and f[0].isdigit():
            owners.setdefault(f[0], {"comm": f[2], "whip": f[3] == "1"})
    return owners


def wildcard_listeners(proc, public, owners=None):
    """Wildcard listeners outside the public set, as (proto, port, owner).
    proc maps tcp/tcp6/udp/udp6 to the /proc/net table text; public maps
    tcp/udp to allowed ports, and udp_range to the ephemeral [low, high]. owners
    maps a socket inode to its process ({"comm", "whip"}). In the ephemeral
    range only a MistOutWebRTC push out to a WHIP target may hold a wildcard
    UDP socket: the WebRTC listener's STUN relay is connected to 224.0.0.224,
    and a WHEP or WHIP session's sockets are bound to 224.0.0.224 or connected
    to the peer. owner is the process name, or "" when it is unknown."""
    owners = owners or {}
    seen = set()
    for table, text in proc.items():
        proto = "tcp" if table.startswith("tcp") else "udp"
        for p, addr, port, inode in parse_proc_net(text, proto):
            if addr.upper() not in WILDCARD_ADDRS:
                continue
            if port in set(public.get(p, [])):
                continue
            owner = owners.get(inode) or {}
            low, high = (public.get(f"{p}_range") or [0, -1])
            if p == "udp" and low <= port <= high and owner.get("comm") == "MistOutWebRTC" and owner.get("whip"):
                continue
            seen.add((p, port, owner.get("comm", "")))
    return sorted(seen)


def deleted_leftovers(deleted, edges):
    """Edge paths still holding a deleted artifact, per "<kind> <hash>" entity.
    deleted is [{"kind","hash"}]; edges maps an edge to the paths under its
    storage root. A path belongs to an artifact when its name is the hash (a
    DVR tree) or starts with "<hash>." (media, .partial, .dtsh, .gop, .blocks)."""
    out = {}
    for d in deleted:
        h = d["hash"]
        problems = []
        for edge, paths in sorted(edges.items()):
            hits = sorted(p for p in paths if os.path.basename(p.rstrip("/")) == h
                          or os.path.basename(p.rstrip("/")).startswith(h + "."))
            if hits:
                problems.append(f"{edge} keeps {len(hits)} path(s): {' '.join(hits[:6])}")
        if problems:
            out[f"{d['kind']} {h}"] = problems
    return out


# A synced clip or VOD whose .dtsh index has not reached storage this long
# after its last change makes every cold node index the whole file itself. The
# freeze carries the index with the media and the index sync follows a node's
# next report (inventory every 30-60 s); 15 minutes covers the retried attempts.
INDEX_SETTLE_S = 900
INDEX_SIDECARS = (".dtsh", ".gop", ".partial", ".blocks", ".tmp")


def media_index_violations(artifacts, edges, now, settle_s=INDEX_SETTLE_S):
    """Media whose .dtsh index is missing from storage or does not describe the
    bytes beside it, per "<kind> <hash>" entity. artifacts is [{kind, hash,
    sizeBytes, syncStatus, indexStored, changedAt, reference}] for ready clips
    and VODs; a reference is a cell's pointer to media another cell stores, and
    says nothing about its size or index, which the home cell's row holds. edges
    maps an edge to its files [{path, size, mtime}]. Mist reads every
    media file through the relay, so its own header-age check never runs: an
    index older than its media file, or a media file of another size than the
    artifact (the previous version of a chapter finalized again), would hand
    Mist a header for other bytes."""
    out = {}
    artifacts = [a for a in artifacts if not a.get("reference")]
    by_hash = {a["hash"]: a for a in artifacts}
    for a in artifacts:
        if a.get("syncStatus") == "synced" and not a.get("indexStored") and now - a.get("changedAt", now) > settle_s:
            out.setdefault(f"{a['kind']} {a['hash']}", []).append(
                f"media stored {int(now - a['changedAt'])}s ago without its .dtsh index; every cold node indexes it again")
    for edge, files in sorted(edges.items()):
        mtimes = {f["path"]: f["mtime"] for f in files}
        for f in files:
            name = os.path.basename(f["path"])
            stem, dot, ext = name.partition(".")
            a = by_hash.get(stem)
            if a is None or not dot or "." in ext or any(name.endswith(x) for x in INDEX_SIDECARS):
                continue
            # upload/ holds the uploaded source a VOD is processed from, not its media.
            if "/vod/" not in f["path"] and "/clips/" not in f["path"]:
                continue
            entity = f"{a['kind']} {a['hash']}"
            want = a.get("sizeBytes") or 0
            if want and f["size"] != want:
                out.setdefault(entity, []).append(
                    f"{edge} holds {f['path']} of {f['size']} bytes, the artifact is {want} bytes (another version)")
            index = mtimes.get(f["path"] + ".dtsh")
            if index is not None and index < f["mtime"]:
                out.setdefault(entity, []).append(
                    f"{edge} keeps {f['path']}.dtsh written {f['mtime'] - index:.0f}s before its media")
    return out


def reclaimed_outside_artifact(segments):
    """Reclaimed segments, per "dvr <hash>" entity, whose ledger row does not
    describe deleted copies held by the chapter artifact. 'reclaimed' claims
    the local file and the S3 recovery object are gone and the finalized
    artifact of the owning chapter holds the media. Fails a segment that
    artifact does not provably hold (outside its media span, left out of its
    dispatch, recorded after it, or a chapter that records no dispatch
    provenance), one whose node never acknowledged a local delete (a presumed
    loss, upload_unfinished, or a retention settlement), and one whose S3
    object is still listed. Each segment carries dvr, name, sequence, startMs,
    endMs, dropReason, objectListed (None when the store was not read) and its
    owner's state, mediaStartMs, mediaEndMs, sourceMaxSequence (None when
    unset) and omittedSequences."""
    out = {}
    for seg in segments:
        why = None
        if seg.get("ownerState") not in ("frozen", "reclaimed"):
            why = f"its owning chapter is {seg.get('ownerState') or 'missing'}"
        elif seg.get("mediaStartMs") is None or seg.get("mediaEndMs") is None:
            why = "its owning chapter records no media span"
        elif seg["startMs"] < seg["mediaStartMs"] or seg["endMs"] > seg["mediaEndMs"]:
            why = f"it lies outside the chapter's media {fmt_ms(seg['mediaStartMs'])}..{fmt_ms(seg['mediaEndMs'])}"
        elif seg.get("sourceMaxSequence") is None:
            why = "its owning chapter records no dispatch provenance (source_max_sequence)"
        elif seg["sequence"] > seg["sourceMaxSequence"]:
            why = f"it was recorded after the chapter's dispatch (sequence {seg['sequence']} > {seg['sourceMaxSequence']})"
        elif seg["sequence"] in (seg.get("omittedSequences") or []):
            why = f"the chapter's dispatch left it out (sequence {seg['sequence']})"
        elif seg.get("dropReason") in ("upload_unfinished", "retention_expired"):
            why = f"its node never acknowledged a local delete (drop reason {seg['dropReason']})"
        elif seg.get("objectListed"):
            why = "its S3 recovery object still exists"
        if why:
            out.setdefault(f"dvr {seg['dvr']}", []).append(
                f"segment {seg['name']} [{fmt_ms(seg['startMs'])}..{fmt_ms(seg['endMs'])}) was reclaimed but {why}")
    return out


# Segment statuses whose media the recording holds: an object in S3 (uploaded,
# deleted_local, orphan_unreachable) or, once reclaimed, the finalized chapter
# that owns the segment.
STORED_SEGMENT = ("uploaded", "deleted_local", "orphan_unreachable", "reclaimed")
# Segment statuses that keep a recording partial (CompleteRepairedPartialDVR's guard).
MISSING_SEGMENT = ("lost_local", "pending", "failed_upload")
DVR_CHAPTER_OK = ("finalized", "frozen", "reclaimed")
DVR_CHAPTER_FAILED = ("failed_source_missing", "failed_permanent")
DVR_HANDOFF_INTERRUPTED = "recording_source_handoff_interrupted"
# An ended recording's node offers its unstored segments again every 10 s with
# the sync backoff (at most 60 s); one still awaited this long after the end
# while its node reports in is never uploaded.
DVR_AWAIT_BOUND_MS = 300_000


def awaited(status, drop_reason):
    """A segment that has not reached storage and may still: lost_local with
    upload_unfinished is FinalizeDVR's presumption, every other loss is proof."""
    return status in ("pending", "failed_upload") or (status == "lost_local" and drop_reason == "upload_unfinished")


def recording_status_violations(recordings, now_ms, await_ms=DVR_AWAIT_BOUND_MS):
    """Ended recordings whose status disagrees with the media they hold, per
    "dvr <hash>" entity, and the notes of failed chapters that only report a
    loss. Each recording carries dvr, status (completed | completed_partial |
    failed), error, endedMs, segments ({status: count}), awaited
    ([{status, dropReason, node, connected, count}]) and chapters
    ([{chapterId, state, reason, startMs, endMs, playback, stored}], where
    playback is the playback artifact's status and stored counts the segments
    the chapter owns whose object is in S3).

    failed             no stored segment and no chapter with a ready playback
    completed          stored media, every chapter finalized/frozen/reclaimed,
                       no lost_local, pending or failed_upload segment
    completed_partial  stored media and a lost_local, pending or failed_upload
                       segment, or the writer handoff was interrupted
    any                a failed chapter names its reason, and owns no segment in
                       S3 unless the recording is completed (then it fails too);
                       no segment is awaited await_ms after the end while the
                       node holding it reports in
    """
    out, notes = {}, {}
    for rec in recordings:
        entity = f"dvr {rec['dvr']}"
        status, segs, chapters = rec["status"], rec.get("segments") or {}, rec.get("chapters") or []
        problems = out.setdefault(entity, [])
        stored = {s: segs[s] for s in STORED_SEGMENT if segs.get(s)}
        missing = {s: segs[s] for s in MISSING_SEGMENT if segs.get(s)}
        playable = [c for c in chapters if c.get("playback") == "ready"]
        tally = ", ".join(f"{n} {s}" for s, n in sorted(segs.items()) if n) or "no segments"
        if status == "failed":
            if stored or playable:
                held = ", ".join(f"{n} {s}" for s, n in stored.items())
                if playable:
                    held += (", " if held else "") + f"{len(playable)} chapter(s) with a ready playback"
                problems.append(f"is failed ({rec.get('error') or 'no reason'}) but holds stored media: {held}")
        elif not stored and not playable:
            problems.append(f"is {status} but holds no stored media ({tally})")
        if status == "completed":
            if missing:
                problems.append("is completed but misses segments: " + ", ".join(f"{n} {s}" for s, n in missing.items()))
            for c in chapters:
                if c["state"] not in DVR_CHAPTER_OK and c["state"] not in DVR_CHAPTER_FAILED:
                    problems.append(f"is completed but chapter {c['chapterId'][:12]} [{fmt_ms(c.get('startMs'))}..{fmt_ms(c.get('endMs'))}) is still {c['state']}")
        if status == "completed_partial" and not missing and rec.get("error") != DVR_HANDOFF_INTERRUPTED:
            problems.append(f"is completed_partial but misses no segment ({tally})")
        for c in chapters:
            if c["state"] not in DVR_CHAPTER_FAILED:
                continue
            where = f"chapter {c['chapterId'][:12]} [{fmt_ms(c.get('startMs'))}..{fmt_ms(c.get('endMs'))}) {c['state']}"
            reason = c.get("reason") or ""
            if not reason:
                problems.append(f"{where} records no failure reason")
            elif status == "completed":
                problems.append(f"{where} in a completed recording: {reason}")
            elif c.get("stored"):
                problems.append(f"{where} owns {c['stored']} segment(s) in S3: {reason}")
            else:
                notes.setdefault(entity, []).append(f"{where}: {reason}")
        ended = rec.get("endedMs") or 0
        for a in rec.get("awaited") or []:
            if not awaited(a["status"], a.get("dropReason") or ""):
                continue
            if ended and a.get("connected") and now_ms - ended >= await_ms:
                kind = a["status"] + (f" ({a['dropReason']})" if a.get("dropReason") else "")
                problems.append(f"{a['count']} {kind} segment(s) on connected node {a.get('node') or '?'} "
                                f"still unstored {(now_ms - ended) // 1000}s after the recording ended")
        if not problems:
            del out[entity]
    return out, notes


# Commodore's and the cell's clock readings of one recording's end may differ.
RETENTION_TOLERANCE_S = 3600


def fmt_date(seconds):
    return time.strftime("%Y-%m-%d %H:%M", time.gmtime(seconds))


def retention_choice_violations(recordings):
    """Ended recordings that their cell would delete before the customer's
    choice, per "dvr <hash>" entity. Each carries dvr, endedS, unresolved (the
    choice could not be read when it was created and nothing settled it since),
    choiceDays (0 = keep forever, None = not recorded), override (the retention
    was set on the recording itself), overrideUntilS (None = keep forever) and
    media ([{hash, untilS}], the recording and its chapters at the cell, untilS
    None = keep forever). A horizon later than the choice is no violation: it may
    have been granted."""
    out = {}
    for rec in recordings:
        problems = []
        if rec["unresolved"]:
            problems.append("the customer's retention choice was never settled")
        elif rec["override"] or rec["choiceDays"] is not None:
            if rec["override"]:
                chosen = rec["overrideUntilS"]
            else:
                chosen = rec["endedS"] + rec["choiceDays"] * 86400 if rec["choiceDays"] else None
            for m in rec["media"]:
                if m["untilS"] is None or (chosen is not None and m["untilS"] + RETENTION_TOLERANCE_S >= chosen):
                    continue
                want = "forever" if chosen is None else f"until {fmt_date(chosen)}"
                what = "it" if m["hash"] == rec["dvr"] else f"its chapter {m['hash'][:12]}"
                problems.append(f"{what} is kept until {fmt_date(m['untilS'])}, but the customer chose {want}")
        if problems:
            out[f"dvr {rec['dvr']}"] = problems
    return out


# ---- allowlist, scenario attribution, result lines ---------------------------


class Report:
    """Result lines. A finding names the scenario that owns one of its ids in
    the run's ledgers (owners.py); without one, the scenario whose window holds
    its time, or every scenario whose window does when several ran at once."""

    def __init__(self, allow, windows, owners=None):
        self.allow = allow
        self.windows = windows
        self.owners = owners or {}
        self.used = set()
        self.fail = 0
        self.blocked = 0
        self.passed = 0

    def scenario_of(self, epoch):
        if not epoch:
            return "unknown scenario"
        best = None
        within = []
        for name, start, end in self.windows:
            if start <= epoch <= end:
                within.append(name)
            elif start <= epoch:
                best = f"after {name}"
        if len(within) == 1:
            return within[0]
        if within:
            return "unknown, concurrent: " + ", ".join(sorted(set(within)))
        return best or "bring-up"

    def allowed(self, invariant, entity, detail):
        for i, (scenario, inv, ent, rx, reason) in enumerate(self.allow):
            if inv == invariant and ent == entity and re.search(rx, detail):
                self.used.add(i)
                return f"{scenario}: {reason}"
        return None

    def check(self, invariant, entity, problems, at=None, scenario=None, ids=()):
        scenario = scenario or owners.owner_of(self.owners, ids) or self.scenario_of(at)
        bad = []
        for p in problems:
            why = self.allowed(invariant, entity, p)
            if why:
                print(f"ALLOW sweep[{invariant}]: {entity} ({scenario}): {p} -- allowlisted by {why}")
            else:
                bad.append(p)
        for p in bad:
            self.fail += 1
            print(f"FAIL  sweep[{invariant}]: {entity} ({scenario}): {p}")
        if not bad:
            self.passed += 1
        return not bad

    def block(self, invariant, why):
        self.blocked += 1
        print(f"BLOCKED  sweep[{invariant}]: {why}")

    def note(self, invariant, text):
        print(f"PASS  sweep[{invariant}]: {text}")

    def unused_allow(self):
        for i, (scenario, inv, ent, rx, reason) in enumerate(self.allow):
            if i not in self.used:
                print(f"NOTE  sweep: allowlist entry of {scenario} ({inv} {ent} /{rx}/) matched nothing")


def load_allow(paths, since):
    """Allowlist entries written at or after since. The file lives in a state
    directory that outlives a run, so an entry of an earlier run, or one
    without its write time, never explains this run's failures."""
    out = []
    for path in paths:
        if not path or not os.path.exists(path):
            continue
        with open(path) as f:
            for line in f:
                parts = line.rstrip("\n").split("\t")
                if len(parts) != 6 or line.startswith("#"):
                    continue
                try:
                    written = int(parts[5])
                except ValueError:
                    continue
                if written >= since:
                    out.append(tuple(parts[:5]))
    return out


def load_windows(path):
    out = []
    if path and os.path.exists(path):
        with open(path) as f:
            for line in f:
                parts = line.rstrip("\n").split("\t")
                if len(parts) == 3:
                    out.append((parts[0], int(parts[1]), int(parts[2]) if parts[2] else 2**62))
    return out


# ---- collectors ---------------------------------------------------------------

# The gateway limits each tenant's requests per minute, and the sweep reads
# every object of a run. A rate-limited read is sent again within these bounds.
RATE_LIMIT_ATTEMPTS = 5
RATE_LIMIT_MAX_WAIT = 120
RATE_LIMIT_DEFAULT_WAIT = 5


def rate_limit_wait(headers, body):
    """Seconds a 429 asks to wait: Retry-After, else the body's retry_after,
    else the default."""
    for value in (headers.get("Retry-After"), body.get("retry_after")):
        try:
            return max(1, int(value))
        except (TypeError, ValueError):
            continue
    return RATE_LIMIT_DEFAULT_WAIT


class Sources:
    def __init__(self, env):
        self.env = env
        self.bridge = env.get("BRIDGE_URL", "http://bridge:18000")
        self.token = env.get("STACK_API_TOKEN", "")
        self.tenant = env.get("STACK_TENANT_ID", "")
        self.ch_url = env.get("CLICKHOUSE_URL", "")
        self.chandler = env.get("CHANDLER_URL", "")
        # A deployed target is read over SSH (staging-access.sh); the stack directly.
        self.access_script = ""
        if env.get("STACK_TARGET", "stack") == "staging":
            self.access_script = os.path.join(os.path.dirname(os.path.abspath(__file__)), "staging-access.sh")

    def gql(self, query, variables=None):
        """The GraphQL response. A response that is not one becomes errors
        naming its HTTP status. Only a read is sent again when rate-limited."""
        body = json.dumps({"query": query, "variables": variables or {}}).encode()
        attempts = RATE_LIMIT_ATTEMPTS if query.lstrip().startswith(("query", "{")) else 1
        waited = 0
        for attempt in range(1, attempts + 1):
            req = urllib.request.Request(self.bridge + "/graphql", data=body, headers={
                "Authorization": "Bearer " + self.token, "Content-Type": "application/json"})
            try:
                with urllib.request.urlopen(req, timeout=30) as r:
                    return json.loads(r.read().decode())
            except urllib.error.HTTPError as e:
                try:
                    answer = json.loads(e.read().decode())
                except Exception:
                    answer = None
                if not isinstance(answer, dict):
                    answer = {}
                wait = rate_limit_wait(e.headers, answer)
                if e.code == 429 and attempt < attempts and waited + wait <= RATE_LIMIT_MAX_WAIT:
                    time.sleep(wait)
                    waited += wait
                    continue
                if answer.get("errors"):
                    return answer
                said = gql_errors(answer)
                return {"errors": [{"message": f"HTTP {e.code}" + (f" {said}" if said else "")}]}
            except Exception as e:
                return {"errors": [{"message": f"{type(e).__name__}: {e}"}]}

    def access(self, *args, stdin=""):
        """Output of staging-access.sh (a deployed target's SSH reads), or None."""
        try:
            r = subprocess.run(["bash", self.access_script, *args], input=stdin, capture_output=True, text=True,
                               timeout=120)
        except (OSError, subprocess.TimeoutExpired):
            return None
        if r.returncode != 0:
            print(f"    {args[0]}: {r.stderr.strip()[:160]}", file=sys.stderr)
            return None
        return r.stdout

    def ch(self, sql):
        """Rows of a TSV query, or None when ClickHouse is not reachable."""
        if self.access_script:
            text = self.access("ch", stdin=sql + " FORMAT TSV")
            if text is None:
                return None
            return [line.split("\t") for line in text.splitlines() if line]
        if not self.ch_url:
            return None
        try:
            req = urllib.request.Request(self.ch_url, data=(sql + " FORMAT TSV").encode())
            with urllib.request.urlopen(req, timeout=60) as r:
                text = r.read().decode()
        except Exception as e:
            print(f"    clickhouse: {type(e).__name__}: {str(e)[:160]}", file=sys.stderr)
            return None
        return [line.split("\t") for line in text.splitlines() if line]

    def pg(self, db, sql):
        """Rows of a psql query as the service's own role, or None."""
        if self.access_script:
            text = self.access("pg", db, stdin=sql)
            if text is None:
                return None
            return [line.split("|") for line in text.splitlines() if line]
        cmd = ["psql", "-h", self.env.get("PG_HOST", "postgres"), "-p", self.env.get("PG_PORT", "5432"),
               "-U", db, "-d", db, "-v", "ON_ERROR_STOP=1", "-Atc", sql]
        try:
            r = subprocess.run(cmd, capture_output=True, text=True, timeout=60, stdin=subprocess.DEVNULL,
                               env={**os.environ, "PGPASSWORD": self.env.get("POSTGRES_PASSWORD", "")})
        except (OSError, subprocess.TimeoutExpired):
            return None
        if r.returncode != 0:
            return None
        return [line.split("|") for line in r.stdout.splitlines() if line]

    def dvr_objects(self, s3_url):
        """Object keys under a recording's s3://bucket/prefix, or None when the
        store cannot be listed (no URL, no store keys, or a failed request)."""
        if not s3_url.startswith("s3://") or not self.env.get("STACK_S3_ACCESS_KEY", "frameworks"):
            return None
        bucket, _, prefix = s3_url[len("s3://"):].partition("/")
        if not bucket or not prefix:
            return None
        try:
            keys, truncated = s3_list_prefix(bucket, prefix.rstrip("/") + "/")
        except Exception as e:
            print(f"    s3 list {bucket}: {type(e).__name__}: {str(e)[:160]}", file=sys.stderr)
            return None
        return None if truncated else keys

    def edge_listing(self, service, root):
        """Paths under an edge's storage root, or None when unreadable."""
        if self.access_script:
            text = self.access("edge-ls", service, root, "3")
            return None if text is None else text.split()
        project = self.env.get("COMPOSE_PROJECT_NAME", "")
        cid = (docker("compose", "-p", project, "ps", "-q", service) or "").strip()
        if not cid:
            return []
        listing = docker("exec", cid, "find", root, "-maxdepth", "3")
        return None if listing is None else listing.split()

    def edge_files(self, service, root):
        """Files under an edge's storage root as [{path, size, mtime}], or None
        when unreadable."""
        if self.access_script:
            text = self.access("edge-stat", service, root, "3")
        else:
            project = self.env.get("COMPOSE_PROJECT_NAME", "")
            cid = (docker("compose", "-p", project, "ps", "-q", service) or "").strip()
            if not cid:
                return []
            text = docker("exec", cid, "find", root, "-maxdepth", "3", "-type", "f", "-printf", "%p\\t%s\\t%T@\\n")
        if text is None:
            return None
        files = []
        for line in text.splitlines():
            parts = line.split("\t")
            if len(parts) == 3:
                files.append({"path": parts[0], "size": int(parts[1]), "mtime": float(parts[2])})
        return files

    def fetch(self, url):
        candidates = [url]
        m = re.search(r"(/assets/.*)$", url)
        if m and self.chandler:
            candidates.append(self.chandler.rstrip("/") + m.group(1))
        last = ""
        for u in candidates:
            try:
                with urllib.request.urlopen(u, timeout=20) as r:
                    return r.read().decode("utf-8", "replace"), None
            except Exception as e:
                last = f"{u}: {type(e).__name__}: {str(e)[:120]}"
        return None, last


def s3_list_prefix(bucket, prefix):
    """s3-prefix-empty.py's signed listing: (keys, truncated)."""
    import importlib.util
    path = os.path.join(os.path.dirname(os.path.abspath(__file__)), "s3-prefix-empty.py")
    spec = importlib.util.spec_from_file_location("s3_prefix_empty", path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module.list_prefix(bucket, prefix)


def gql_errors(resp):
    """The messages of a GraphQL response's errors, or the error of an answer
    the gateway gave in place of one."""
    errs = resp.get("errors") or []
    if not errs and resp.get("error"):
        return ": ".join(str(resp[k]) for k in ("error", "message") if resp.get(k))[:300]
    return "; ".join(e.get("message", "?") for e in errs)[:300]


def relay_id(typ, raw):
    return base64.b64encode(f"{typ}:{raw}".encode()).decode()


ARTIFACT_FIELDS = """key kind id hash playbackId streamId status errorMessage createdAt durationSeconds
  thumbnailAssets{spriteVttUrl assetKey} tracks{type codec width height}"""


def list_artifacts(src, since, ids=None):
    """Filter before the settle wait so other workers' recordings cannot hold it open."""
    out, offset = [], 0
    while True:
        r = src.gql(f"query($i:StorageArtifactsInput){{storageArtifactsConnection(input:$i){{nodes{{{ARTIFACT_FIELDS}}} hasNextPage}}}}",
                    {"i": {"first": 100, "offset": offset, "sort": "CREATED_AT", "direction": "DESC"}})
        conn = (r.get("data") or {}).get("storageArtifactsConnection")
        if not conn:
            return None, gql_errors(r)
        older = False
        for n in conn["nodes"]:
            if iso_epoch(n.get("createdAt")) < since:
                older = True
                continue
            out.append(n)
        if older or not conn.get("hasNextPage"):
            return (out if ids is None else ledger_scoped(out, ids)), None
        offset += 100


def iso_epoch(stamp):
    if not stamp:
        return 0
    s = re.sub(r"\.\d+", "", stamp).replace("Z", "+00:00")
    try:
        from datetime import datetime
        return int(datetime.fromisoformat(s).timestamp())
    except ValueError:
        return 0


READY = {"VOD": {"ready"}, "CHAPTER": {"ready"}, "CLIP": {"ready"}, "DVR": {"completed", "ready"}}
PENDING = {"uploading", "processing", "queued", "requested", "pending", "recording", "finalizing", "freezing"}


def artifact_state_problems(a):
    status = (a.get("status") or "").lower()
    if status in READY.get(a["kind"], {"ready"}):
        return []
    if status in PENDING:
        return [f"still {status}"]
    detail = f" ({a['errorMessage']})" if a.get("errorMessage") else ""
    return [f"status {status or '?'}{detail}"]


def roundtrip_problems(src, a):
    """The artifact resolves through its type query by hash and by the relay id
    the API returned for it, and through node(id), each answering the same hash."""
    out = []
    if a["kind"] in ("VOD", "CHAPTER"):
        typ, query, field = "VodAsset", "vodAsset", "artifactHash"
    elif a["kind"] == "CLIP":
        typ, query, field = "Clip", "clip", "clipHash"
    else:
        return out
    by_hash = src.gql(f"query($id:ID!){{{query}(id:$id){{id {field}}}}}", {"id": a["hash"]})
    obj = (by_hash.get("data") or {}).get(query)
    if not obj or obj.get(field) != a["hash"]:
        out.append(f"{query}(id: hash) -> {gql_errors(by_hash) or json.dumps(obj)}")
        rid = relay_id(typ, a["hash"])
    else:
        rid = obj["id"]
    by_id = src.gql(f"query($id:ID!){{{query}(id:$id){{id {field}}}}}", {"id": rid})
    obj = (by_id.get("data") or {}).get(query)
    if not obj or obj.get(field) != a["hash"] or obj.get("id") != rid:
        out.append(f"{query}(id: {rid}) -> {gql_errors(by_id) or json.dumps(obj)}")
    node = src.gql(f"query($id:ID!){{node(id:$id){{id ... on {typ}{{{field}}}}}}}", {"id": rid})
    obj = (node.get("data") or {}).get("node")
    if not obj or obj.get(field) != a["hash"] or obj.get("id") != rid:
        out.append(f"node(id: {rid}) -> {gql_errors(node) or json.dumps(obj)}")
    return out


def thumbnail_problems(src, a, min_duration):
    if a["kind"] == "DVR":
        return []
    duration = a.get("durationSeconds") or 0
    assets = a.get("thumbnailAssets")
    if not duration and a["kind"] in ("VOD", "CHAPTER"):
        r = src.gql("query($id:ID!){vodAsset(id:$id){durationMs thumbnailAssets{spriteVttUrl assetKey}}}", {"id": a["hash"]})
        v = (r.get("data") or {}).get("vodAsset") or {}
        duration = (v.get("durationMs") or 0) / 1000
        assets = assets or v.get("thumbnailAssets")
    if not assets:
        return ["ready without thumbnails"] if duration >= min_duration else []
    text, err = src.fetch(assets["spriteVttUrl"])
    if text is None:
        return [f"sprite VTT unreadable: {err}"]
    return vtt_violations(text, duration)


def requested_heights(processes):
    """Rendition heights a processing job's processes ask for: Livepeer target
    profiles and AV resolutions."""
    out = set()
    for p in processes:
        if p.get("process") == "Livepeer":
            out |= {int(t.get("height") or 0) for t in p.get("target_profiles") or []}
        elif p.get("process") == "AV" and re.match(r"^\d+x\d+$", str(p.get("resolution") or "")):
            out.add(int(str(p["resolution"]).split("x")[1]))
    return {h for h in out if h > 0}


def rendition_violations(processes, tracks):
    """Renditions never upscale, so a job owes the renditions below its
    source's height; any owed one must have left a second video track."""
    video = [t for t in tracks if t.get("type") == "video" and (t.get("codec") or "").upper() not in ("JPEG", "PNG")]
    if not video:
        return ["finalized without a video track"]
    source = max(int(t.get("height") or 0) for t in video)
    owed = sorted(h for h in requested_heights(processes) if h < source)
    if owed and len(video) < 2:
        return [f"processing owed renditions at {', '.join(f'{h}p' for h in owed)} below the {source}p source "
                f"but the artifact has {len(video)} video track(s)"]
    return []


def rendition_problems(src, a, foghorn_dbs):
    """A processing job that owed renditions left them on the finalized artifact."""
    if a["kind"] != "VOD":
        return []
    procs = None
    for db in foghorn_dbs:
        rows = src.pg(db, f"SELECT COALESCE(processes_json,'') FROM foghorn.processing_jobs WHERE artifact_hash='{a['hash']}' "
                          f"AND job_type <> 'thumbnail' ORDER BY created_at DESC LIMIT 1")
        if rows:
            procs = rows[0][0]
            break
    if not procs:
        return []
    try:
        processes = [p for p in json.loads(procs) if isinstance(p, dict)]
    except ValueError:
        return []
    return rendition_violations(processes, a.get("tracks") or [])


def dvr_chapters(src, dvr_hash):
    chapters, token = [], None
    while True:
        v = {"d": dvr_hash, "n": 1000}
        if token:
            v["t"] = token
        r = src.gql("query($d:ID!,$n:Int,$t:String){dvrChapters(dvrId:$d,pageSize:$n,pageToken:$t){chapters{chapterId state startMs endMs isCurrent playbackId segmentCount hasGaps lastFailureReason} nextPageToken}}", v)
        page = (r.get("data") or {}).get("dvrChapters")
        if page is None:
            return None, gql_errors(r)
        chapters += page["chapters"]
        token = page.get("nextPageToken")
        if not token:
            return chapters, None


def dvr_chapter_lookups(src, dvr_hash, chapters):
    """Fetches every listed chapter with the range the list gave for it. After
    a miss the chapters are listed once more, so a chapter reclaimed or expired
    between the list and its fetch is not reported."""
    lookups, relist = [], None
    for c in chapters:
        if empty_listed_range(c):
            lookups.append({"listed": c, "fetched": None, "error": None})
            continue
        r = src.gql("query($d:ID!,$s:Float!,$e:Float!){dvrChapter(dvrId:$d,startMs:$s,endMs:$e){chapterId state wallClockStartUnixMs wallClockEndUnixMs}}",
                    {"d": dvr_hash, "s": c.get("startMs"), "e": c.get("endMs")})
        lookup = {"listed": c, "fetched": (r.get("data") or {}).get("dvrChapter"), "error": gql_errors(r) or None}
        if lookup["error"] or not lookup["fetched"]:
            if relist is None:
                again, _ = dvr_chapters(src, dvr_hash)
                # A second list that fails leaves the miss as it was.
                relist = {x.get("chapterId"): x for x in again} if again is not None else False
            if relist is not False:
                lookup["relisted"] = relist.get(c.get("chapterId"))
        lookups.append(lookup)
    return lookups


def recording_range(src, foghorn_dbs, dvr_hash):
    for db in foghorn_dbs:
        rows = src.pg(db, f"SELECT COALESCE(floor(EXTRACT(EPOCH FROM started_at)*1000)::bigint,0), "
                          f"COALESCE(floor(EXTRACT(EPOCH FROM ended_at)*1000)::bigint,0) "
                          f"FROM foghorn.artifacts WHERE artifact_hash='{dvr_hash}'")
        if rows:
            return {"startMs": int(rows[0][0] or 0), "endMs": int(rows[0][1] or 0)}
    return {}


ANALYTICS_TABLES = ["stream_health_samples", "viewer_connection_events", "routing_decisions", "client_qoe_samples",
                    "track_list_events", "stream_event_log", "viewer_sessions_final", "stream_sessions_final",
                    "processing_events"]


def collect_analytics(src, since, foghorn_dbs, scope):
    t = src.tenant
    rows = src.ch(f"SELECT toString(stream_id), internal_name, event_type, toUnixTimestamp(timestamp) FROM periscope.stream_event_log "
                  f"WHERE tenant_id = toUUID('{t}') AND timestamp >= toDateTime({since}) AND event_type IN ('stream_start','stream_end')")
    if rows is None:
        return None
    events = [{"stream": r[0], "name": r[1], "type": r[2], "ts": int(r[3])} for r in rows
              if scope is None or r[0] in scope]
    rows = src.ch(f"SELECT toString(stream_id), source_started_at_ms, source_ended_at_ms FROM periscope.stream_sessions_final "
                  f"WHERE tenant_id = toUUID('{t}') AND source_ended_at_ms >= {since * 1000}") or []
    finals = [{"stream": r[0], "started_ms": int(r[1]), "ended_ms": int(r[2])} for r in rows
              if scope is None or r[0] in scope]
    sessions = None
    for db in foghorn_dbs:
        rows = src.pg(db, f"SELECT stream_internal_name, floor(EXTRACT(EPOCH FROM started_at))::bigint, "
                          f"COALESCE(floor(EXTRACT(EPOCH FROM ended_at))::bigint, 0) FROM foghorn.ingest_sessions "
                          f"WHERE tenant_id='{t}' AND started_at >= to_timestamp({since}) AND projection_state <> 'pending'")
        if rows is None:
            continue
        sessions = (sessions or []) + [{"name": r[0], "started": int(r[1]), "ended": int(r[2])} for r in rows]
    if sessions is not None and scope is not None:
        names = {bare_name(e["name"]) for e in events}
        sessions = [g for g in sessions if bare_name(g["name"]) in names]
    return {"events": events, "finals": finals, "sessions": sessions}


def collect_runtime(src, since, streams):
    """Inputs of runtime_violations for the run's streams, or None when
    ClickHouse is not reachable."""
    if not streams:
        return {"finals": [], "runtime": {}, "processed_ms": 0, "live": set()}
    t = src.tenant
    ids = ",".join(f"toUUID('{s}')" for s in sorted(streams))
    rows = src.ch("SELECT max(last_processed_projection_ms) FROM periscope.ledger_rebuild_cursors_v2 "
                  "WHERE ledger_name = 'stream_runtime_5m'")
    if rows is None:
        return None
    processed_ms = int(rows[0][0] or 0) if rows else 0
    rows = src.ch(f"SELECT toString(stream_id), source_started_at_ms, source_ended_at_ms, latest_projection_version_ms "
                  f"FROM periscope.stream_sessions_final_v WHERE tenant_id = toUUID('{t}') AND stream_id IN ({ids}) "
                  f"AND closed_reason = 'final' AND source_ended_at_ms >= {since * 1000}") or []
    finals = [{"stream": r[0], "started_ms": int(r[1]), "ended_ms": int(r[2]), "projected_ms": int(r[3])} for r in rows]
    rows = src.ch(f"SELECT toString(stream_id), sum(active_seconds), uniqExact(window_start), uniqExact(source_event_id) "
                  f"FROM periscope.stream_runtime_5m_v WHERE tenant_id = toUUID('{t}') AND stream_id IN ({ids}) "
                  f"GROUP BY stream_id") or []
    runtime = {r[0]: {"seconds": int(r[1]), "windows": int(r[2]), "keys": int(r[3])} for r in rows}
    rows = src.ch(f"SELECT toString(stream_id) FROM periscope.stream_state_current FINAL "
                  f"WHERE tenant_id = toUUID('{t}') AND stream_id IN ({ids}) AND status = 'live'") or []
    return {"finals": finals, "runtime": runtime, "processed_ms": processed_ms, "live": {r[0] for r in rows}}


# A viewer final is one Mist session lifecycle. Mist derives the session id
# from the stream, viewer address and playback token, so a viewer resuming a
# playback after Mist ended its session starts a second lifecycle under the
# same id on the same node; each lifecycle has its own USER_END source_event_id.
RECORD_KEYS = {"viewer_sessions_final": ("node_id", "session_id", "source_event_id")}


def record_key(table, columns):
    """The columns whose values identify one record of an analytics table: its
    RECORD_KEYS entry, else event_id, else session_id, else ingest_id (the
    Kafka record identity)."""
    if table in RECORD_KEYS and all(name in columns for name in RECORD_KEYS[table]):
        return RECORD_KEYS[table]
    for name in ("event_id", "session_id", "ingest_id"):
        if name in columns:
            return (name,)
    return ()


def duplicate_count(table, columns, rows):
    """(rows, distinct record keys) of a table's rows, given as value lists in
    the order of columns."""
    key = record_key(table, columns)
    at = [columns.index(name) for name in key]
    return len(rows), len({tuple(row[i] for i in at) for row in rows})


DUPLICATE_EXAMPLES = 5


def short_value(value, width=80):
    text = str(value)
    return text if len(text) <= width else text[:width] + "..."


def duplicate_details(table, columns, rows, limit=DUPLICATE_EXAMPLES):
    """Lines naming up to limit duplicated record keys among a table's rows,
    given as value lists in the order of columns: the key's values, how many
    rows carry it, and every column whose values differ between those rows."""
    key = record_key(table, columns)
    at = [columns.index(name) for name in key]
    groups = {}
    for row in rows:
        groups.setdefault(tuple(row[i] for i in at), []).append(row)
    dups = [(k, rs) for k, rs in groups.items() if len(rs) > 1]
    lines = []
    for k, rs in dups[:limit]:
        differ = []
        for i, name in enumerate(columns):
            values = []
            for r in rs:
                v = short_value(r[i])
                if v not in values:
                    values.append(v)
            if len(values) > 1:
                differ.append(f"{name}=[{' | '.join(values)}]")
        named = ", ".join(f"{n}={short_value(v)}" for n, v in zip(key, k))
        lines.append(f"{named}: {len(rs)} rows, " + (f"differing in {'; '.join(differ)}" if differ else "identical"))
    if len(dups) > limit:
        lines.append(f"... and {len(dups) - limit} more duplicated key(s)")
    return lines


def duplicate_rows(src, streams):
    """count() - uniqExact(record key) per analytics table over the run's
    streams: a redelivered Kafka record written twice. A table with
    duplicates also gets duplicate_details of its first duplicated keys."""
    if not streams:
        return {}
    ids = ",".join(f"toUUID('{s}')" for s in sorted(streams))
    out = {}
    for table in ANALYTICS_TABLES:
        columns = [c[0] for c in src.ch(f"SELECT name FROM system.columns WHERE database='periscope' "
                                         f"AND table='{table}' ORDER BY position") or []]
        key = record_key(table, columns)
        if not key:
            continue
        keys = ", ".join(key)
        rows = src.ch(f"SELECT count(), uniqExact(tuple({keys})) FROM periscope.{table} WHERE stream_id IN ({ids})")
        if not rows:
            continue
        count, uniq = int(rows[0][0]), int(rows[0][1])
        details = []
        if count != uniq:
            dup_rows = src.ch(f"SELECT {', '.join(columns)} FROM periscope.{table} WHERE stream_id IN ({ids}) "
                              f"AND ({keys}) IN (SELECT {keys} FROM periscope.{table} WHERE stream_id IN ({ids}) "
                              f"GROUP BY {keys} HAVING count() > 1 ORDER BY {keys} LIMIT {DUPLICATE_EXAMPLES})")
            details = duplicate_details(table, columns, dup_rows or [])
        out[f"{table} [{keys}]"] = (count, uniq, details)
    return out


def docker(*args):
    try:
        r = subprocess.run(["docker", *args], capture_output=True, text=True, timeout=60)
    except (OSError, subprocess.TimeoutExpired):
        return None
    return r.stdout if r.returncode == 0 else None


def run(args):
    env = os.environ
    src = Sources(env)
    since = args.since
    report = Report(load_allow(args.allow, since), load_windows(args.windows), owners.load([args.ledger], since))
    if not re.fullmatch(r"[0-9a-fA-F]{8}(?:-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}", src.tenant or ""):
        report.block("artifacts", "sweep requires a valid tenant UUID")
        return 2
    staging = env.get("STACK_TARGET", "stack") == "staging"
    foghorn_dbs = [d for d in (env.get("FOGHORN_A_DB", "foghorn"), env.get("FOGHORN_B_DB", "foghorn_b")) if d]
    if src.pg(foghorn_dbs[0], "SELECT 1") is None:
        foghorn_dbs = []
    deadline = time.time() + args.wait
    started = time.time()
    lifecycle_urls = env.get("LIFECYCLE_METRICS_URLS", "").split()
    lifecycle_first = [src.fetch(u)[0] for u in lifecycle_urls] if not staging else []

    # ---- analytics ----
    owned = ledger_ids(args.ledger, since) if env.get("STACK_SWEEP_SCOPE") == "ledger" else None
    if owned is not None and not owned:
        report.block("artifacts", "ledger-scoped sweep has no owned ids")
        return 2
    scope = None
    if staging or owned is not None:
        scope = set(ledger_streams(args.ledger, since))
        if not scope and owned is None:
            scope = None
    data = None
    while True:
        data = collect_analytics(src, since, foghorn_dbs, scope)
        if data is None or not analytics_violations(**data) or time.time() >= deadline:
            break
        time.sleep(10)
    if data is None:
        report.block("analytics", "ClickHouse is not reachable (CLICKHOUSE_URL)")
    else:
        bad = analytics_violations(**data)
        first_seen = {}
        for e in data["events"]:
            first_seen[e["stream"]] = min(first_seen.get(e["stream"], e["ts"]), e["ts"])
            first_seen[bare_name(e["name"])] = first_seen[e["stream"]]
        for g in data["sessions"] or []:
            first_seen.setdefault(bare_name(g["name"]), g["started"])
        streams = {e["stream"] for e in data["events"]}
        for key, problems in sorted(bad.items()):
            report.check("analytics", key, problems, at=first_seen.get(key), ids=(key, bare_name(key)))
        report.note("analytics", f"{len(streams) - len(bad)}/{len(streams)} streams have their stream_end and final session row"
                    + ("" if data["sessions"] is not None else " (Foghorn sessions unreadable: ClickHouse-only check)"))
        dups = duplicate_rows(src, streams)
        for table, (count, uniq, details) in dups.items():
            if not report.check("analytics", table, [f"{count - uniq} duplicate row(s) of {count}"] if count != uniq else [],
                                scenario="run"):
                for line in details:
                    print(f"      {line}")
        if dups:
            report.note("analytics", f"duplicate check over {len(dups)} tables, {len(streams)} streams")
        # The runtime ledger rebuilds every five minutes behind a settlement
        # lag, so a stream is judged once the rebuild cursor passed its finals.
        while True:
            rt = collect_runtime(src, since, streams)
            if rt is None or time.time() >= deadline or all(
                    f["stream"] in rt["live"] or f["projected_ms"] < rt["processed_ms"] for f in rt["finals"]):
                break
            time.sleep(10)
        if rt is None:
            report.block("analytics", "ClickHouse is not reachable for the stream runtime ledger")
        else:
            bad, judged = runtime_violations(**rt)
            for stream, problems in sorted(bad.items()):
                report.check("analytics", f"runtime {stream}", problems, at=first_seen.get(stream), ids=(stream, bare_name(stream)))
            report.note("analytics", f"{judged - len(bad)}/{judged} ended streams the runtime ledger processed hold "
                        f"their final sessions' runtime ({len({f['stream'] for f in rt['finals']})} with final sessions)")

    # ---- artifacts, api, dvr ----
    artifacts, err = list_artifacts(src, since, owned)
    while artifacts is not None and time.time() < deadline and any(
            (a.get("status") or "").lower() in PENDING for a in artifacts):
        time.sleep(10)
        artifacts, err = list_artifacts(src, since, owned)
    if artifacts is None:
        report.block("artifacts", f"storageArtifactsConnection: {err}")
        artifacts = []
    kinds = {}
    recordings = 0
    for a in artifacts:
        kinds[a["kind"]] = kinds.get(a["kind"], 0) + 1
        at = iso_epoch(a.get("createdAt"))
        entity = f"{a['kind'].lower()} {a['hash']}"
        state = artifact_state_problems(a)
        ids = (a.get("hash"), a.get("playbackId"), a.get("streamId"))
        report.check("artifacts", entity, state, at=at, ids=ids)
        report.check("api", entity, roundtrip_problems(src, a), at=at, ids=ids)
        if not state:
            report.check("artifacts", entity, thumbnail_problems(src, a, args.thumb_min) + rendition_problems(src, a, foghorn_dbs), at=at, ids=ids)
        if a["kind"] == "DVR" and (a.get("status") or "").lower() in READY["DVR"]:
            recordings += 1
            chapters, cerr = dvr_chapters(src, a["hash"])
            if chapters is None:
                report.check("dvr", entity, [f"dvrChapters: {cerr}"], at=at, ids=ids)
            else:
                report.check("dvr", entity, chapter_violations(recording_range(src, foghorn_dbs, a["hash"]), chapters), at=at, ids=ids)
                report.check("dvr", entity, chapter_lookup_violations(dvr_chapter_lookups(src, a["hash"], chapters)), at=at, ids=ids)
    report.note("artifacts", "checked " + (", ".join(f"{n} {k}" for k, n in sorted(kinds.items())) or "no artifacts"))
    report.note("dvr", f"checked the chapters of {recordings} ended recording(s)")
    deleted_artifact_checks(report, src, foghorn_dbs, since, max(deadline, time.time() + 120), owned)
    dvr_reclaim_checks(report, src, foghorn_dbs, since, owned)
    media_index_checks(report, src, foghorn_dbs, since, owned)
    thumbnail_leftover_checks(report, src, foghorn_dbs)
    dvr_status_checks(report, src, foghorn_dbs, since, deadline, owned=owned)
    dvr_retention_checks(report, src, foghorn_dbs, since, max(deadline, time.time() + RETENTION_SETTLE_S), owned=owned)
    # Foghorn's recovery drain re-sends an owed stop once it is two minutes old.
    dvr_stop_obligation_checks(report, src, foghorn_dbs, since, max(deadline, time.time() + 300), owned=owned)

    # ---- streams: round-trip captured before each deletion, plus live ones ----
    entries = ledger_entries(args.ledger, since)
    for e in entries:
        # A stream created from a `bash -c ... _` helper carries "_" as its scenario.
        if not re.match(r"^\d\d-", e.get("scenario") or ""):
            e["scenario"] = report.scenario_of(e.get("t"))
    deleted = {e["id"]: e for e in entries if e.get("kind") == "deleted"}
    listed, lerr = list_stream_ids(src)
    if listed is None:
        report.block("api", f"streamsConnection: {lerr}")
        listed = set()
    # A stream a scenario deleted without delete_stream (a raw deleteStream) is
    # absent from the listing and has no pre-deletion answer to check.
    live = {e["id"]: e for e in entries if e.get("kind") == "created" and e["id"] not in deleted and e["id"] in listed}
    for sid, entry in live.items():
        entry = dict(entry)
        entry["stream"] = src.gql("query($id:ID!){stream(id:$id){id streamId}}", {"id": sid})
        entry["node"] = src.gql("query($id:ID!){node(id:$id){id ... on Stream{streamId}}}", {"id": sid})
        deleted[sid] = entry
    for sid, entry in deleted.items():
        problems = []
        when = "before deletion" if entry.get("kind") == "deleted" else "at the sweep"
        for query in ("stream", "node"):
            resp = entry.get(query) or {}
            obj = (resp.get("data") or {}).get(query)
            if not obj or obj.get("id") != sid:
                problems.append(f"{query}(id: {sid}) {when} -> {gql_errors(resp) or json.dumps(obj)}")
        report.check("api", f"stream {sid}", problems, scenario=entry.get("scenario"))
    report.note("api", f"{len(deleted)} streams round-tripped ({len(live)} still present at the sweep)")

    # ---- lifecycle ----
    # Every scenario that holds a downgrade, spends a balance, expires a grant
    # or closes a tenant (49, 50 among them) must leave its recovery work done.
    if staging:
        report.note("lifecycle", "staging's lifecycle alert inputs are the doctor's account_recovery check")
    elif not lifecycle_urls:
        report.block("lifecycle", "LIFECYCLE_METRICS_URLS names no Purser or Commodore /metrics endpoint")
    else:
        while True:
            last = [src.fetch(u) for u in lifecycle_urls]
            unread = [f"{u}: {err}" for u, (text, err) in zip(lifecycle_urls, last) if text is None]
            bad = lifecycle_alert_problems([t or "" for t in lifecycle_first], [t or "" for t, _ in last])
            if unread or not bad or time.time() >= deadline:
                break
            time.sleep(10)
        if unread:
            report.block("lifecycle", "; ".join(unread))
        else:
            for alert, _, _, _, _ in LIFECYCLE_ALERTS:
                report.check("lifecycle", alert, bad.get(alert, []), scenario="run")
            report.note("lifecycle", f"{len(LIFECYCLE_ALERTS)} lifecycle alerts quiet on {len(lifecycle_urls)} replica(s)"
                        if not bad else f"{len(bad)} lifecycle alert(s) would fire")

    # ---- host ----
    if staging:
        report.note("host", "staging host health is the doctor's Host crashes and Listeners checks")
    else:
        host_checks(report, args)
    report.unused_allow()
    print(f"\nsweep: PASS={report.passed} FAIL={report.fail} BLOCKED={report.blocked} ({time.time() - started:.0f}s)")
    if report.fail:
        return 1
    return 2 if report.blocked else 0


EDGE_STORAGE = "/data/storage"


def in_artifact_scope(owned, artifact_hash, stream, stream_id):
    return owned is None or not owned.isdisjoint((artifact_hash, stream, bare_name(stream), stream_id))


def deleted_artifact_checks(report, src, foghorn_dbs, since, deadline, owned=None):
    """No edge keeps a file of an artifact deleted during the run. A delete an
    active read's lease defers completes when the read ends, so the check waits
    until deadline for the edges to settle."""
    when = {}
    for db in foghorn_dbs:
        rows = src.pg(db, f"""SELECT artifact_type, artifact_hash, extract(epoch FROM updated_at)::bigint,
            COALESCE(stream_internal_name, ''), COALESCE(stream_id::text, '')
            FROM foghorn.artifacts WHERE status = 'deleted' AND updated_at >= to_timestamp({int(since)})
            AND tenant_id = '{src.tenant}'
            AND artifact_type IN ('vod', 'clip', 'chapter', 'dvr')""")
        if rows is None:
            report.block("artifacts", f"{db}: deleted artifacts unreadable")
            return
        for kind, h, at, stream, stream_id in rows:
            if in_artifact_scope(owned, h, stream, stream_id):
                when.setdefault(h, (kind, int(at), stream))
    deleted = [{"kind": kind, "hash": h} for h, (kind, _, _) in sorted(when.items())]
    services = [os.environ.get("STACK_EDGE_A_SERVICE", "edge"), os.environ.get("STACK_EDGE_B_SERVICE", "edge-b")]
    root = os.environ.get("STACK_EDGE_STORAGE_DIR", EDGE_STORAGE)
    while True:
        edges = {}
        for svc in services:
            listing = src.edge_listing(svc, root)
            if listing is None:
                report.block("artifacts", f"edge {svc}: storage listing failed")
                return
            if listing:
                edges[svc] = listing
        left = deleted_leftovers(deleted, edges)
        if not left or time.time() >= deadline:
            break
        time.sleep(10)
    for d in deleted:
        entity = f"{d['kind']} {d['hash']}"
        _, at, stream = when[d["hash"]]
        report.check("artifacts", entity, left.get(entity, []), at=at, ids=(d["hash"], stream, bare_name(stream)))
    report.note("artifacts", f"{len(deleted) - len(left)}/{len(deleted)} deleted artifacts left no file on {len(edges)} edge(s)")


def media_index_checks(report, src, foghorn_dbs, since, owned=None):
    """Every ready clip and VOD of the run has its .dtsh index in storage once
    settled, and every edge copy of its media is the stored version with an
    index no older than the media (media_index_violations)."""
    artifacts = []
    for db in foghorn_dbs:
        rows = src.pg(db, f"""SELECT artifact_type, artifact_hash, COALESCE(size_bytes, 0), COALESCE(sync_status, ''),
            (COALESCE(dtsh_synced, false) AND COALESCE(active_dtsh_key, '') <> '')::text,
            extract(epoch FROM updated_at)::bigint, COALESCE(stream_internal_name, ''), COALESCE(stream_id::text, ''),
            federated_pointer::text
            FROM foghorn.artifacts WHERE status = 'ready' AND artifact_type IN ('vod', 'clip')
            AND created_at >= to_timestamp({int(since)}) AND tenant_id = '{src.tenant}'""")
        if rows is None:
            report.block("media-index", f"{db}: artifacts unreadable")
            return
        for kind, h, size, sync, stored, at, stream, stream_id, reference in rows:
            if in_artifact_scope(owned, h, stream, stream_id):
                artifacts.append({"kind": kind, "hash": h, "sizeBytes": int(size), "syncStatus": sync,
                                  "indexStored": stored == "true", "changedAt": int(at),
                                  "reference": reference == "true"})
    services = [os.environ.get("STACK_EDGE_A_SERVICE", "edge"), os.environ.get("STACK_EDGE_B_SERVICE", "edge-b")]
    root = os.environ.get("STACK_EDGE_STORAGE_DIR", EDGE_STORAGE)
    edges = {}
    for svc in services:
        files = src.edge_files(svc, root)
        if files is None:
            report.block("media-index", f"edge {svc}: storage listing failed")
            return
        if files:
            edges[svc] = files
    bad = media_index_violations(artifacts, edges, time.time())
    artifacts = [a for a in artifacts if not a["reference"]]
    for a in artifacts:
        entity = f"{a['kind']} {a['hash']}"
        report.check("media-index", entity, bad.get(entity, []), at=a["changedAt"], ids=(a["hash"],))
    report.note("media-index", f"{len(artifacts) - len(bad)}/{len(artifacts)} ready clips and VODs have a stored index matching their edge copies")


# Foghorn collects a displaced thumbnail version 5 minutes after it was
# displaced and a failed attempt 7 minutes after it expired, once a minute.
# The margin covers a few of those runs.
THUMBNAIL_SUPERSEDED_S = 5 * 60
THUMBNAIL_FAILED_SETTLE_S = 7 * 60
THUMBNAIL_COLLECT_MARGIN_S = 5 * 60


def thumbnail_leftover_checks(report, src, foghorn_dbs):
    """No cell keeps a displaced thumbnail version or a failed thumbnail
    attempt past its window. The check covers the whole cell, whoever owns the
    asset: collection is oldest first, so one asset's backlog delays them all."""
    for db in foghorn_dbs:
        rows = src.pg(db, f"""SELECT kind, count(*), max(late)::bigint FROM (
            SELECT 'displaced version' AS kind, extract(epoch FROM NOW() - superseded_at) - {THUMBNAIL_SUPERSEDED_S} AS late
            FROM foghorn.thumbnail_task_assignment WHERE status = 'published' AND superseded_at IS NOT NULL
            UNION ALL
            SELECT 'failed attempt', extract(epoch FROM NOW() - expiry) - {THUMBNAIL_FAILED_SETTLE_S}
            FROM foghorn.thumbnail_task_assignment WHERE status = 'failed') leftover
            WHERE late > {THUMBNAIL_COLLECT_MARGIN_S} GROUP BY kind ORDER BY kind""")
        if rows is None:
            report.block("thumbnails", f"{db}: thumbnail attempts unreadable")
            continue
        problems = [f"{count} {kind}(s) not collected, the oldest due {late}s ago" for kind, count, late in rows]
        if report.check("thumbnails", db, problems):
            report.note("thumbnails", f"{db}: no displaced version or failed attempt is past its window")


def dvr_reclaim_checks(report, src, foghorn_dbs, since, owned=None):
    """Reclaimed segments of retained recordings must describe deleted copies
    held by a finalized owner (reclaimed_outside_artifact). Deleting a DVR
    removes its chapter rows but retains the segment history."""
    sql = f"""SELECT s.artifact_hash, s.segment_name, s.sequence, s.media_start_ms, s.media_end_ms,
        COALESCE(o.state, ''), COALESCE(o.actual_media_start_ms::text, ''), COALESCE(o.actual_media_end_ms::text, ''),
        COALESCE(o.source_max_sequence::text, ''), extract(epoch FROM a.created_at)::bigint,
        COALESCE(a.stream_internal_name, ''), COALESCE(a.stream_id::text, ''),
        COALESCE(s.drop_reason, ''), COALESCE(array_to_string(o.source_omitted_sequences, ','), ''),
        COALESCE(s.s3_key, ''), COALESCE(a.s3_url, '')
        FROM foghorn.dvr_segments s JOIN foghorn.artifacts a ON a.artifact_hash = s.artifact_hash
        LEFT JOIN LATERAL (SELECT c.state, c.actual_media_start_ms, c.actual_media_end_ms, c.source_max_sequence,
            c.source_omitted_sequences
            FROM foghorn.dvr_chapters c WHERE c.artifact_hash = s.artifact_hash
            AND c.start_ms <= s.media_start_ms AND c.end_ms > s.media_start_ms
            ORDER BY c.start_ms DESC LIMIT 1) o ON true
        WHERE s.status = 'reclaimed' AND a.artifact_type = 'dvr' AND a.status <> 'deleted'
        AND a.created_at >= to_timestamp({int(since)}) AND a.tenant_id = '{src.tenant}'"""
    segments, created, streams, urls = [], {}, {}, {}
    for db in foghorn_dbs:
        rows = src.pg(db, sql)
        if rows is None:
            report.block("dvr", f"{db}: reclaimed DVR segments unreadable")
            return
        for h, name, seq, start, end, state, mstart, mend, maxseq, at, stream, stream_id, reason, omitted, key, url in rows:
            if not in_artifact_scope(owned, h, stream, stream_id):
                continue
            streams[f"dvr {h}"] = (h, stream, bare_name(stream))
            opt = lambda v: int(v) if v != "" else None
            segments.append({"dvr": h, "name": name, "sequence": int(seq), "startMs": int(start), "endMs": int(end),
                             "ownerState": state, "mediaStartMs": opt(mstart), "mediaEndMs": opt(mend),
                             "sourceMaxSequence": opt(maxseq), "dropReason": reason,
                             "omittedSequences": [int(v) for v in omitted.split(",") if v != ""],
                             "s3Key": key, "objectListed": None})
            urls[h] = url
            created[f"dvr {h}"] = int(at)
    listed, unread = {}, 0
    for h, url in urls.items():
        keys = src.dvr_objects(url) if url.startswith("s3://") else None
        if keys is None:
            unread += 1
            continue
        listed[h] = keys
    for seg in segments:
        keys = listed.get(seg["dvr"])
        if keys is not None and seg["s3Key"]:
            seg["objectListed"] = any(k == seg["s3Key"] or k.endswith("/" + seg["s3Key"]) for k in keys)
    bad = reclaimed_outside_artifact(segments)
    for entity, problems in sorted(bad.items()):
        report.check("dvr", entity, problems, at=created.get(entity), ids=streams.get(entity, ()))
    report.note("dvr", f"{len(segments)} reclaimed segment(s) checked against their chapter artifact and the "
                f"object store ({len(listed)} recording(s) listed, {unread} not listable)")


# Background repair settles a recording within one SettledDVRRepairer pass
# (5 minutes) plus FinalizeDVR's upload window (about a minute).
DVR_SETTLE_MS = 420_000


def collect_recording_media(src, foghorn_dbs, since, owned=None):
    """The ended recordings created since the run started, with their segment
    tally, awaited segments and chapters (recording_status_violations), keyed
    by hash; None when a Foghorn database is unreadable."""
    t, s = src.tenant, int(since)
    scope = f"""a.artifact_type = 'dvr' AND a.status IN ('completed', 'completed_partial', 'failed')
        AND NOT a.federated_pointer AND a.tenant_id = '{t}' AND a.created_at >= to_timestamp({s})"""
    recs = {}
    for db in foghorn_dbs:
        # Free text (error, failure reason) is the last column: it may hold the separator.
        rows = src.pg(db, f"""SELECT a.artifact_hash, a.status,
            COALESCE(floor(EXTRACT(EPOCH FROM a.ended_at) * 1000)::bigint, 0), extract(epoch FROM a.created_at)::bigint,
            COALESCE(a.stream_internal_name, ''), COALESCE(a.stream_id::text, ''),
            COALESCE((SELECT string_agg(g.status || '=' || g.n, ',') FROM (SELECT status, count(*) AS n
                FROM foghorn.dvr_segments WHERE artifact_hash = a.artifact_hash GROUP BY status) g), ''),
            COALESCE(a.error_message, '')
            FROM foghorn.artifacts a WHERE {scope}""")
        awaited_rows = src.pg(db, f"""SELECT s.artifact_hash, s.status, COALESCE(s.drop_reason, ''), COALESCE(s.node_id, ''),
            EXISTS (SELECT 1 FROM foghorn.node_lifecycle l WHERE l.node_id = s.node_id
                AND l.last_updated > LOCALTIMESTAMP - interval '120 seconds'), count(*)
            FROM foghorn.dvr_segments s JOIN foghorn.artifacts a ON a.artifact_hash = s.artifact_hash
            WHERE {scope} AND s.status IN ('pending', 'failed_upload', 'lost_local')
            GROUP BY 1, 2, 3, 4, 5""")
        chapter_rows = src.pg(db, f"""SELECT c.artifact_hash, c.chapter_id, c.state, c.start_ms, c.end_ms, COALESCE(p.status, ''),
            (SELECT count(*) FROM foghorn.dvr_segments s WHERE s.artifact_hash = c.artifact_hash
                AND s.media_start_ms >= c.start_ms AND s.media_start_ms < c.end_ms
                AND s.status IN ('uploaded', 'deleted_local', 'orphan_unreachable')),
            COALESCE(c.last_failure_reason, '')
            FROM foghorn.dvr_chapters c JOIN foghorn.artifacts a ON a.artifact_hash = c.artifact_hash
            LEFT JOIN foghorn.artifacts p ON p.artifact_hash = c.playback_artifact_hash
            WHERE {scope}""")
        if rows is None or awaited_rows is None or chapter_rows is None:
            return None
        for h, status, ended, created, stream, stream_id, tally, *err in rows:
            err = "|".join(err)
            if not in_artifact_scope(owned, h, stream, stream_id):
                continue
            segs = {}
            for part in filter(None, tally.split(",")):
                k, _, n = part.partition("=")
                segs[k] = int(n)
            recs[h] = {"dvr": h, "status": status, "error": err, "endedMs": int(ended), "segments": segs,
                       "awaited": [], "chapters": [], "createdAt": int(created),
                       "ids": (h, stream, bare_name(stream), stream_id)}
        for h, status, reason, node, connected, n in awaited_rows:
            if h in recs:
                recs[h]["awaited"].append({"status": status, "dropReason": reason, "node": node,
                                           "connected": connected == "t", "count": int(n)})
        for h, cid, state, start, end, playback, stored, *reason in chapter_rows:
            reason = "|".join(reason)
            if h in recs:
                recs[h]["chapters"].append({"chapterId": cid, "state": state, "reason": reason, "startMs": int(start),
                                            "endMs": int(end), "playback": playback, "stored": int(stored)})
    return recs


def dvr_status_checks(report, src, foghorn_dbs, since, deadline, poll=10, owned=None):
    """Every ended recording's status agrees with the media it holds
    (recording_status_violations). Background jobs (settled repair, chapter
    finalize, reclaim) may still be converging when the run ends, so a
    violation is judged once the recording ended DVR_SETTLE_MS ago, or at
    deadline if that is later."""
    while True:
        recs = collect_recording_media(src, foghorn_dbs, since, owned)
        if recs is None:
            report.block("dvr", "recording status, segment ledger or chapters unreadable")
            return
        now_ms = int(time.time() * 1000)
        bad, notes = recording_status_violations(list(recs.values()), now_ms)
        wait_until = max([deadline] + [(recs[e[4:]]["endedMs"] + DVR_SETTLE_MS) / 1000 for e in bad])
        if not bad or time.time() >= wait_until:
            break
        time.sleep(poll)
    for entity, lines in sorted(notes.items()):
        for line in lines:
            report.note("dvr", f"{entity}: {line}")
    for entity, problems in sorted(bad.items()):
        rec = recs[entity[4:]]
        report.check("dvr", entity, problems, at=rec["createdAt"], ids=rec["ids"])
    report.note("dvr", f"{len(recs) - len(bad)}/{len(recs)} ended recording(s) hold the media their status says")


# Commodore settles a retention it could not read within one pass of its sweep
# (5 minutes).
RETENTION_SETTLE_S = 420


def collect_recording_retention(src, foghorn_dbs, since, owned=None):
    """The ended recordings created since the run started, for
    retention_choice_violations; None when a database is unreadable."""
    t, recs = src.tenant, {}
    choices = src.pg("commodore", f"""SELECT dvr_hash, retention_unresolved, COALESCE(retention_choice_days::text, ''),
        COALESCE(retention_source, '') = 'per_asset_override', COALESCE(floor(EXTRACT(EPOCH FROM retention_override_until))::bigint::text, '')
        FROM commodore.dvr_recordings WHERE tenant_id = '{t}' AND created_at >= to_timestamp({int(since)})""")
    if choices is None:
        return None
    choice = {r[0]: r[1:] for r in choices}
    for db in foghorn_dbs:
        rows = src.pg(db, f"""SELECT a.artifact_hash, m.artifact_hash, COALESCE(floor(EXTRACT(EPOCH FROM m.retention_until))::bigint::text, ''),
            floor(EXTRACT(EPOCH FROM a.ended_at))::bigint, extract(epoch FROM a.created_at)::bigint,
            COALESCE(a.stream_internal_name, ''), COALESCE(a.stream_id::text, '')
            FROM foghorn.artifacts a JOIN foghorn.artifacts m ON m.tenant_id = a.tenant_id AND m.status <> 'deleted'
                AND (m.artifact_hash = a.artifact_hash OR m.artifact_hash IN
                    (SELECT c.playback_artifact_hash FROM foghorn.dvr_chapters c WHERE c.artifact_hash = a.artifact_hash))
            WHERE a.artifact_type = 'dvr' AND a.status IN ('completed', 'completed_partial', 'failed') AND a.ended_at IS NOT NULL
              AND NOT a.federated_pointer AND a.tenant_id = '{t}' AND a.created_at >= to_timestamp({int(since)})""")
        if rows is None:
            return None
        for h, media, until, ended, created, stream, stream_id in rows:
            if h not in choice or not in_artifact_scope(owned, h, stream, stream_id):
                continue
            unresolved, days, override, override_until = choice[h]
            rec = recs.setdefault(h, {"dvr": h, "endedS": int(ended), "unresolved": unresolved == "t",
                                      "choiceDays": int(days) if days else None, "override": override == "t",
                                      "overrideUntilS": int(override_until) if override_until else None,
                                      "media": [], "createdAt": int(created), "ids": (h, stream, bare_name(stream))})
            rec["media"].append({"hash": media, "untilS": int(until) if until else None})
    return recs


def dvr_retention_checks(report, src, foghorn_dbs, since, deadline, poll=10, owned=None):
    """No ended recording goes before the customer chose, in either cell."""
    while True:
        recs = collect_recording_retention(src, foghorn_dbs, since, owned)
        if recs is None:
            report.block("dvr", "recording retention or the customer's choice unreadable")
            return
        bad = retention_choice_violations(list(recs.values()))
        if not bad or time.time() >= deadline:
            break
        time.sleep(poll)
    for entity, problems in sorted(bad.items()):
        rec = recs[entity[4:]]
        report.check("dvr", entity, problems, at=rec["createdAt"], ids=rec["ids"])
    report.note("dvr", f"{len(recs) - len(bad)}/{len(recs)} ended recording(s) are kept as long as the customer chose")


def dvr_stop_obligation_checks(report, src, foghorn_dbs, since, deadline, poll=10, owned=None):
    """Every recording created during the run ends owing its edge no stop. An owed
    stop is re-sent until the edge's DVRStopped settles the recording, so one
    still owed at the deadline is a recording that never settles."""
    sql = f"""SELECT artifact_hash, COALESCE(status, ''), extract(epoch FROM created_at)::bigint,
        COALESCE(stream_internal_name, ''), COALESCE(stream_id::text, '')
        FROM foghorn.artifacts WHERE artifact_type = 'dvr' AND dvr_start_dispatch->>'state' = 'stop_pending'
        AND created_at >= to_timestamp({int(since)}) AND tenant_id = '{src.tenant}'"""
    while True:
        owed = {}
        for db in foghorn_dbs:
            rows = src.pg(db, sql)
            if rows is None:
                report.block("dvr", f"{db}: DVR stop obligations unreadable")
                return
            for h, status, at, stream, stream_id in rows:
                if in_artifact_scope(owned, h, stream, stream_id):
                    owed.setdefault(h, (status, int(at), stream))
        if not owed or time.time() >= deadline:
            break
        time.sleep(poll)
    for h, (status, at, stream) in sorted(owed.items()):
        report.check("dvr", f"dvr {h}", [f"its edge is still owed a stop (status {status})"], at=at,
                     ids=(h, stream, bare_name(stream)))
    report.note("dvr", f"{len(owed)} recording(s) created during the run still owe their edge a stop")


def list_stream_ids(src):
    """Relay ids of every stream the API lists for the tenant."""
    ids, after = set(), None
    while True:
        page = {"first": 500}
        if after:
            page["after"] = after
        r = src.gql("query($p:ConnectionInput){streamsConnection(page:$p){nodes{id} pageInfo{hasNextPage endCursor}}}", {"p": page})
        conn = (r.get("data") or {}).get("streamsConnection")
        if not conn:
            return None, gql_errors(r)
        ids |= {n["id"] for n in conn["nodes"]}
        info = conn.get("pageInfo") or {}
        if not info.get("hasNextPage") or not info.get("endCursor"):
            return ids, None
        after = info["endCursor"]


def ledger_entries(path, since):
    if not path or not os.path.exists(path):
        return []
    out = []
    with open(path) as f:
        for line in f:
            try:
                e = json.loads(line)
            except ValueError:
                continue
            if e.get("t", 0) >= since:
                out.append(e)
    return out


def ledger_ids(path, since):
    """Every id the ledger names, whichever scenario or helper wrote it."""
    ids = set()
    for e in owners.entries([path], since):
        ids.update(owners.owned_ids(e))
    return ids


def ledger_scoped(artifacts, ids):
    """The artifacts whose hash, playback id or stream the ledger names: a
    sweep of a tenant that other runs use at the same time
    (STACK_SWEEP_SCOPE=ledger) judges only its own."""
    return [a for a in artifacts if {a.get("hash"), a.get("playbackId"), a.get("streamId")} & ids]


def ledger_streams(path, since):
    return [e["stream_uuid"] for e in ledger_entries(path, since) if e.get("kind") == "created" and e.get("stream_uuid")]


EDGE_PUBLIC = {"tcp": [22, 80, 443, 1935, 5554, 4200], "udp": [443, 8889, 18203]}


class HostBaseline:
    """A container's state before the scenarios (verify.sh): its restart count,
    Docker's OOMKilled flag, and its cgroup's oom_kill count when the flag was
    already set (None when unread)."""

    def __init__(self, restarts=0, oom=False, oom_kills=None):
        self.restarts, self.oom, self.oom_kills = restarts, oom, oom_kills


def load_host_baseline(path):
    """verify.sh's "<service> <restarts> [<oom flag> <oom_kill count or ->]" lines."""
    out = {}
    if not path or not os.path.exists(path):
        return out
    with open(path) as f:
        for line in f:
            p = line.split()
            if len(p) == 2:
                out[p[0]] = HostBaseline(int(p[1]))
            elif len(p) == 4:
                kills = int(p[3]) if p[3].isdigit() else None
                out[p[0]] = HostBaseline(int(p[1]), p[2] == "true", kills)
    return out


def oom_kill_count(cid):
    """The container cgroup's oom_kill count (cgroup v2 memory.events), or None."""
    text = docker("exec", cid, "cat", "/sys/fs/cgroup/memory.events")
    for line in (text or "").splitlines():
        name, _, value = line.partition(" ")
        if name == "oom_kill" and value.strip().isdigit():
            return int(value)
    return None


def stale_oom_flag(before, kills_now):
    """Docker keeps a container's OOMKilled flag until it restarts, so on a
    reused slot it can describe a kill from an earlier run. The flag is stale
    only when it was already set before the scenarios and the cgroup's oom_kill
    count, read both times, has not moved; anything unread counts as a new kill."""
    return before.oom and before.oom_kills is not None and kills_now is not None and kills_now == before.oom_kills


def host_checks(report, args):
    project = os.environ.get("COMPOSE_PROJECT_NAME", "")
    ids = (docker("ps", "-a", "-q", "--filter", f"label=com.docker.compose.project={project}") or "").split()
    if not ids:
        report.block("host", "no docker access to the slot's containers")
        return
    baseline = load_host_baseline(args.baseline)
    out = docker("inspect", "-f", "{{index .Config.Labels \"com.docker.compose.service\"}} {{.RestartCount}} {{.State.OOMKilled}} {{.State.Status}} {{.Id}}", *ids) or ""
    for line in out.splitlines():
        svc, restarts, oom, status, cid = line.split()
        before = baseline.get(svc, HostBaseline())
        problems = []
        if int(restarts) > before.restarts:
            problems.append(f"restarted {int(restarts) - before.restarts} time(s) by its restart policy")
        if oom == "true" and not stale_oom_flag(before, oom_kill_count(cid) if before.oom else None):
            problems.append("OOM-killed")
        report.check("host", f"container {svc}", problems, scenario="run")
        if svc.startswith("foghorn"):
            log_text = docker("compose", "-p", project, "logs", "--no-color", "--no-log-prefix", "--since", str(args.since), svc)
            if log_text is None:
                report.block("host", f"container {svc}: logs unreadable")
            else:
                report.check("host", f"container {svc}", tenant_conflict_drops(log_text), scenario="run")
    for svc in ("edge", "edge-b"):
        cid = (docker("compose", "-p", project, "ps", "-q", svc) or "").strip()
        if not cid:
            continue
        cores = docker("exec", cid, "sh", "-c", "find / -xdev \\( -name core -o -name 'core.[0-9]*' \\) -type f 2>/dev/null | head -5")
        report.check("host", f"container {svc}", [f"core dump {c}" for c in (cores or "").split()], scenario="run")
        report.check("host", f"container {svc}", edge_listener_problems(cid), scenario="run")
        report.check("host", f"container {svc}", edge_privilege_problems(cid), scenario="run")


def edge_listener_problems(cid):
    """Wildcard listeners of an edge container outside its public set, plus
    the ports STACK_SWEEP_EDGE_INTERNAL_PORTS (lib.sh) names."""
    proc = {}
    for table in ("tcp", "tcp6", "udp", "udp6"):
        proc[table] = docker("exec", cid, "cat", f"/proc/net/{table}") or ""
    public = dict(EDGE_PUBLIC)
    public.update(edge_public_extra(cid))
    rng = (docker("exec", cid, "cat", "/proc/sys/net/ipv4/ip_local_port_range") or "").split()
    if len(rng) == 2:
        public["udp_range"] = [int(rng[0]), int(rng[1])]
    for allowed in os.environ.get("STACK_SWEEP_EDGE_INTERNAL_PORTS", "").split():
        p, _, port = allowed.partition("/")
        public.setdefault(p, []).append(int(port))
    # Mist runs as frameworks; root may not read another user's
    # /proc/<pid>/fd in the container without CAP_SYS_PTRACE.
    owners = parse_socket_owners(docker("exec", "-u", "frameworks", cid, "sh", "-c", SOCKET_OWNERS_SH))
    return [listener_problem(p, port, owner) for p, port, owner in wildcard_listeners(proc, public, owners)]


def listener_problem(proto, port, owner):
    who = f" ({owner})" if owner else " (owner unknown)"
    return f"{proto} port {port}{who} listens on every interface outside the edge's public set"


def edge_public_extra(cid):
    """Ports the edge's Mist config sets for its public connectors."""
    text = docker("exec", cid, "sh", "-c", "cat /etc/frameworks/mistserver.conf 2>/dev/null || cat /etc/mistserver.conf 2>/dev/null") or ""
    try:
        conf = json.loads(text)
    except ValueError:
        return {}
    extra = {"tcp": [], "udp": []}
    protos = {"RTMP": "tcp", "RTSP": "tcp", "DTSC": "tcp", "TSSRT": "udp", "WebRTC": "udp"}
    for proto in (conf.get("config") or {}).get("protocols") or []:
        name = proto.get("connector")
        if name in protos and proto.get("port"):
            extra[protos[name]].append(int(proto["port"]))
    return {k: EDGE_PUBLIC[k] + v for k, v in extra.items()}


# ---- CLI ----------------------------------------------------------------------


def main(argv):
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    sub = p.add_subparsers(dest="cmd", required=True)
    r = sub.add_parser("run")
    r.add_argument("--since", type=int, required=True)
    r.add_argument("--windows")
    r.add_argument("--allow", action="append", default=[])
    r.add_argument("--ledger")
    r.add_argument("--baseline")
    r.add_argument("--wait", type=int, default=240)
    r.add_argument("--thumb-min", type=float, default=10.0)
    v = sub.add_parser("vtt")
    v.add_argument("duration", type=float)
    v.add_argument("file")
    c = sub.add_parser("chapters")
    c.add_argument("file")
    lk = sub.add_parser("lookups")
    lk.add_argument("file")
    a = sub.add_parser("analytics")
    a.add_argument("file")
    rt = sub.add_parser("runtime")
    rt.add_argument("file")
    d = sub.add_parser("doctor")
    d.add_argument("file")
    d.add_argument("allow", nargs="?")
    d.add_argument("--kills")
    d.add_argument("--since", type=int, default=0)
    kr = sub.add_parser("kafka-restarts")
    kr.add_argument("file")
    kr.add_argument("restarts")
    kr.add_argument("--now", type=int, required=True)
    kr.add_argument("--window", type=int, required=True)
    rn = sub.add_parser("renditions")
    rn.add_argument("file")
    li = sub.add_parser("listeners")
    li.add_argument("file")
    el = sub.add_parser("edge-listeners")
    el.add_argument("container")
    pv = sub.add_parser("privileges")
    pv.add_argument("file")
    ep = sub.add_parser("edge-privileges")
    ep.add_argument("container")
    rc = sub.add_parser("reclaimed")
    rc.add_argument("file")
    rs = sub.add_parser("recordings")
    rs.add_argument("file")
    rc2 = sub.add_parser("retention")
    rc2.add_argument("file")
    lo = sub.add_parser("leftovers")
    lo.add_argument("file")
    mi = sub.add_parser("media-index")
    mi.add_argument("file")
    lc = sub.add_parser("lifecycle")
    lc.add_argument("file")
    lr = sub.add_parser("lifecycle-rules")
    lr.add_argument("file")
    td = sub.add_parser("trigger-drops")
    td.add_argument("file")
    du = sub.add_parser("duplicates")
    du.add_argument("file")
    o = p.parse_args(argv)

    if o.cmd == "run":
        return run(o)
    if o.cmd == "vtt":
        problems = vtt_violations(open(o.file).read(), o.duration)
    elif o.cmd == "chapters":
        doc = json.load(open(o.file))
        problems = chapter_violations(doc.get("recording") or {}, doc["chapters"])
    elif o.cmd == "lookups":
        problems = chapter_lookup_violations(json.load(open(o.file))["lookups"])
    elif o.cmd == "analytics":
        doc = json.load(open(o.file))
        problems = [f"{k}: {p}" for k, ps in sorted(analytics_violations(doc["events"], doc["finals"], doc.get("sessions")).items()) for p in ps]
    elif o.cmd == "runtime":
        doc = json.load(open(o.file))
        bad, _ = runtime_violations(doc["finals"], doc["runtime"], doc["processed_ms"], set(doc.get("live") or []))
        problems = [f"{k}: {p}" for k, ps in sorted(bad.items()) for p in ps]
    elif o.cmd == "doctor":
        allow = []
        if o.allow:
            for line in open(o.allow):
                if line.strip() and not line.startswith("#"):
                    rx, _, reason = line.rstrip("\n").partition("\t")
                    allow.append((rx, reason))
        kills = {}
        if o.kills and os.path.exists(o.kills):
            for line in open(o.kills):
                fields = line.rstrip("\n").split("\t")
                if len(fields) == 3 and fields[0].isdigit() and int(fields[0]) >= o.since:
                    kills[(fields[1], fields[2])] = kills.get((fields[1], fields[2]), 0) + 1
        rows = doctor_failures(open(o.file).read(), allow, kills)
        for detail, reason in rows:
            print(f"ALLOW {detail} -- {reason}" if reason else f"FAIL  {detail}")
        return 1 if any(reason is None for _, reason in rows) else 0
    elif o.cmd == "kafka-restarts":
        restarts = []
        for line in open(o.restarts):
            fields = line.rstrip("\n").split("\t")
            if len(fields) == 3 and fields[2].isdigit():
                restarts.append((fields[0], fields[1], int(fields[2])))
        problems, recent = kafka_restart_problems(open(o.file).read(), restarts, o.now, o.window)
        if not recent:
            print(f"NOTE  no Kafka controller restarted in the last {o.window}s")
        elif not problems:
            print(f"PASS  Kafka KRaft quorum passed after {len(recent)} controller restart(s) in the last {o.window}s")
        problems = [f"FAIL  {p}" for p in problems]
    elif o.cmd == "renditions":
        doc = json.load(open(o.file))
        problems = rendition_violations(doc["processes"], doc["tracks"])
    elif o.cmd == "listeners":
        doc = json.load(open(o.file))
        problems = [f"{p} {port}" + (f" {owner}" if owner else "")
                    for p, port, owner in wildcard_listeners(doc["proc"], doc["public"], doc.get("owners"))]
    elif o.cmd == "edge-listeners":
        problems = edge_listener_problems(o.container)
    elif o.cmd == "privileges":
        problems = edge_privilege_problems_from(open(o.file).read())
    elif o.cmd == "edge-privileges":
        problems = edge_privilege_problems(o.container)
    elif o.cmd == "reclaimed":
        doc = json.load(open(o.file))
        problems = [f"{k}: {p}" for k, ps in sorted(reclaimed_outside_artifact(doc["segments"]).items()) for p in ps]
    elif o.cmd == "recordings":
        doc = json.load(open(o.file))
        bad, notes = recording_status_violations(doc["recordings"], doc["nowMs"])
        for k, lines in sorted(notes.items()):
            for line in lines:
                print(f"NOTE  {k}: {line}")
        problems = [f"{k}: {p}" for k, ps in sorted(bad.items()) for p in ps]
    elif o.cmd == "retention":
        bad = retention_choice_violations(json.load(open(o.file))["recordings"])
        problems = [f"{k}: {p}" for k, ps in sorted(bad.items()) for p in ps]
    elif o.cmd == "leftovers":
        doc = json.load(open(o.file))
        problems = [f"{k}: {p}" for k, ps in sorted(deleted_leftovers(doc["deleted"], doc["edges"]).items()) for p in ps]
    elif o.cmd == "media-index":
        doc = json.load(open(o.file))
        bad = media_index_violations(doc["artifacts"], doc["edges"], doc["now"])
        problems = [f"{k}: {p}" for k, ps in sorted(bad.items()) for p in ps]
    elif o.cmd == "lifecycle":
        doc = json.load(open(o.file))
        problems = [f"{k}: {p}" for k, ps in sorted(lifecycle_alert_problems(doc["first"], doc["last"]).items()) for p in ps]
    elif o.cmd == "lifecycle-rules":
        problems = lifecycle_rule_drift(open(o.file).read())
    elif o.cmd == "trigger-drops":
        problems = tenant_conflict_drops(open(o.file).read())
    elif o.cmd == "duplicates":
        doc = json.load(open(o.file))
        count, uniq = duplicate_count(doc["table"], doc["columns"], doc["rows"])
        problems = [f"{doc['table']}: {count - uniq} duplicate row(s) of {count}"] if count != uniq else []
        problems += [f"  {line}" for line in duplicate_details(doc["table"], doc["columns"], doc["rows"])]
    for line in problems:
        print(line)
    return 1 if problems else 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
