# OS Tuning - Disable background mutation, apply baseline sysctl/limits

Provisioned nodes ship with Ubuntu's stock defaults — `unattended-upgrades`,
apt timers, `needrestart` auto-restart, `snapd`, `motd-news`, `fwupd-refresh`.
All of these can mutate a host independently of our orchestration. The
`node_tuning` role disables them at provisioning time so the only way a
node ever changes is through `frameworks cluster provision` or
`frameworks cluster os update`.

## Posture

> **Production nodes do not install OS updates in the background.** All
> package installs and upgrades happen during provisioning or via an
> operator-triggered `frameworks cluster os update` command. Ubuntu's apt
> timers, `needrestart` auto-restart, and `snapd` are disabled at
> provisioning time so they cannot independently choose when services
> restart or hosts reboot.

## Architecture

```
provision / release apply flow                update flow
──────────────────────────────                ───────────
node_baseline  (convergeNodeHost; packages,
        │       logs, sshd, fail2ban)
        ▼
node_tuning    (this role)                   frameworks cluster os update --check
        │                                              │
        ├─► apt policy   (disable u-u, timers)         ▼
        ├─► needrestart  (list-only mode)              read-only inventory
        ├─► snapd        (purge + mask)                of pending updates
        ├─► systemd      (mask motd-news, fwupd,
        │                 e2scrub if no LVM)
        ├─► sysctl       (90-frameworks-baseline)
        │   + edge addition (91-frameworks-edge)
        ├─► limits       (10-frameworks-baseline)
        └─► chrony       (managed chrony.conf, core
                          profile only)
                                                       │
                                                       ▼
                                              frameworks cluster os update --apply
                                                       │
                                                       ▼
                                              per-host (serial=1 by default):
                                                lock → apt update
                                                → refuse held/pinned changes
                                                → apt-get upgrade
                                                → needrestart -r l
                                                → systemctl try-restart
                                                → reboot if required
                                                → verify clean
```

## What gets disabled

| Mechanism                                      | Default Ubuntu                        | After node_tuning           |
| ---------------------------------------------- | ------------------------------------- | --------------------------- |
| `APT::Periodic::Update-Package-Lists`          | 1                                     | 0                           |
| `APT::Periodic::Unattended-Upgrade`            | 1                                     | 0                           |
| `APT::Periodic::Download-Upgradeable-Packages` | 0 or 1                                | 0                           |
| `Unattended-Upgrade::Automatic-Reboot`         | false                                 | false (explicit)            |
| `apt-daily.timer`                              | enabled                               | masked                      |
| `apt-daily-upgrade.timer`                      | enabled                               | masked                      |
| `needrestart` restart mode                     | `i` (22.04) / `u` Ubuntu-mode (24.04) | `l` (list only)             |
| `needrestart` `override_rc` for platform units | none                                  | `0` (never restarted)       |
| `needrestart` kernel/microcode prompts         | enabled                               | silenced                    |
| `snapd`                                        | installed + active                    | purged + masked             |
| `motd-news.timer`                              | enabled                               | masked                      |
| `fwupd-refresh.timer`                          | enabled                               | masked                      |
| `e2scrub_all.timer`                            | enabled                               | masked when no LVM detected |

`NEEDRESTART_MODE` in the environment overrides the configured restart mode,
so the drop-in also maps every platform-managed unit to `override_rc = 0`:
`frameworks-*`, Valkey/Redis, PostgreSQL, `yb-master`/`yb-tserver`,
ClickHouse server and Keeper, Kafka, MistServer, Docker/containerd and the
VictoriaMetrics stack. A library upgrade never restarts them; the platform
restarts them in its own rolling order, and `cluster os update` try-restarts
the units needrestart lists.

The role's policy tasks carry the `configure` tag and its verify tasks the
`validate` tag, the tags `cluster provision` and `cluster release apply`
select, so every host (not only standalone edges) converges and verifies the
policy. After writing the drop-ins the role sets at runtime, with
`sysctl -w`, exactly the baseline keys whose running value differs; it never
runs `sysctl --system`, which would also re-apply every other drop-in. The
runtime comparison skips a key that a drop-in sorting after
`90-frameworks-baseline.conf` (or `/etc/sysctl.conf`) sets: that key belongs to
the role writing the later file (Yugabyte's `99-yugabyte.conf` sets
`vm.swappiness`, Redis). The comparison (`Report host baseline runtime drift`)
runs in check mode too, so a correct file whose values were never loaded shows
up in a check-mode plan.

In a container the role still verifies the complete drop-ins. Runtime
changes exclude host-wide limits (`fs.file-max`, `vm.swappiness` and
`kernel.pid_max` on older kernels) and socket buffers controlled by the
container runtime. A privileged test container must leave the runner's
kernel limits alone. VMs and physical hosts apply the full baseline.

## Sysctl baseline (core profile)

| Key                                | Value                                         | Why                                                                                                                                                                                                                                              |
| ---------------------------------- | --------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| `net.core.somaxconn`               | 16384                                         | Default 4096 is small for any server workload.                                                                                                                                                                                                   |
| `net.core.netdev_max_backlog`      | 16384                                         | Bursty NIC handling.                                                                                                                                                                                                                             |
| `net.ipv4.tcp_max_syn_backlog`     | 8192                                          | SYN flood resilience + listen() depth.                                                                                                                                                                                                           |
| `fs.file-max`                      | 2097152                                       | System-wide fd ceiling.                                                                                                                                                                                                                          |
| `kernel.pid_max`                   | 4194304                                       | Linux max; allows container-heavy hosts.                                                                                                                                                                                                         |
| `vm.swappiness`                    | 10                                            | Reduce thrashing on memory-tight DB/cache hosts.                                                                                                                                                                                                 |
| `net.ipv4.ip_local_port_range`     | 32768-60999                                   | Kernel default; keeps automatic source ports clear of platform listen ports, which all sit below 32768 except WireGuard's.                                                                                                                       |
| `net.ipv4.ip_local_reserved_ports` | the host's WireGuard port (mesh members only) | Keeps the one fixed listener inside the range out of automatic source-port assignment. node_tuning is the only writer; a write replaces the whole list. `cluster doctor` fails a host where a planned listener sits inside the range unreserved. |
| `net.core.rmem_max`                | 67108864                                      | Larger socket receive buffer cap.                                                                                                                                                                                                                |
| `net.core.wmem_max`                | 67108864                                      | Larger socket send buffer cap.                                                                                                                                                                                                                   |

## Sysctl additions (edge profile)

| Key                               | Value | Why                                                             |
| --------------------------------- | ----- | --------------------------------------------------------------- |
| `net.ipv4.tcp_notsent_lowat`      | 16384 | Tighter TCP write coalescing for HLS/WebRTC.                    |
| `net.core.default_qdisc`          | fq    | Paced, fair queueing — required for BBR.                        |
| `net.ipv4.tcp_congestion_control` | bbr   | Better-than-cubic over WAN; viewer-experience win on long-haul. |

## Limits baseline

```
*       soft    nofile      1048576
*       hard    nofile      1048576
*       soft    nproc       65535
*       hard    nproc       65535
root    soft    nofile      1048576
root    hard    nofile      1048576
```

PAM limits apply only to new login sessions. The verify task confirms the
file content (and mode) but does not assert `ulimit -n` at runtime —
Ansible's privilege escalation does not establish a PAM session, so an
in-Ansible `ulimit -n` check is not faithful.

## Node baseline: log retention and SSH

`node_baseline` runs before `node_tuning` on every host, in `cluster provision`
and again in every `cluster release apply` host convergence, where only hosts
whose check-mode precheck reports a change converge. Besides the
operator tool packages, owns the host's log bounds and SSH exposure. Its
settings are fixed values, applied on every supported family (Debian,
RedHat, Arch, Alpine):

| Concern                | Setting                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                |
| ---------------------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| journald               | `/etc/systemd/journald.conf.d/frameworks.conf`: `SystemMaxUse=2G`; `SystemKeepFree` is 10% of the filesystem holding `/var/log`, converted to MiB at render time because journald only accepts sizes. journald restarts when the drop-in changes.                                                                                                                                                                                                                                                                      |
| logrotate              | Installed everywhere; `logrotate.timer` enabled on systemd hosts (Arch and EL ship it disabled).                                                                                                                                                                                                                                                                                                                                                                                                                       |
| sshd                   | `/etc/ssh/sshd_config.d/00-frameworks.conf`: key-only (`PasswordAuthentication no`, `KbdInteractiveAuthentication no`, `PermitRootLogin prohibit-password`), `MaxStartups 10:30:60`, `LoginGraceTime 20`. Each file is validated with `sshd -t` before it replaces the live one; a failing complete config is rolled back and sshd is not reloaded.                                                                                                                                                                    |
| fail2ban               | `sshd` jail in `/etc/fail2ban/jail.d/frameworks-sshd.local` (journal backend on systemd hosts, 5 failures in 10 min ban for 1 h). EL installs `epel-release` first.                                                                                                                                                                                                                                                                                                                                                    |
| Docker (compose_stack) | `/etc/docker/daemon.json` `log-driver: local`, `max-size 50m`, `max-file 5`, merged into existing keys; every rendered compose service carries the same `logging:` block. After a successful stack apply, `compose-image-prune.sh` removes the stack's superseded images: per image repository the stack declares, the image its containers run and the newest other one (the previous release, so a rollback needs no pull) stay. Docker refuses to remove an image any container uses, so other stacks' images stay. |

DNS search domains: hosts resolve only fully qualified names, so a search
domain from DHCP or a router advertisement only adds wrong answers. When an
upstream drops a query, glibc and Go retry the name under that suffix, and a
wildcard record there answers with a wrong address. On hosts where
systemd-networkd is active (including netplan's networkd renderer), the role
writes `/etc/systemd/network/<file>.network.d/90-frameworks-no-search-domains.conf`
with `UseDomains=no` under `[DHCPv4]`, `[DHCPv6]` and `[IPv6AcceptRA]` for
every managed link and every `.network` file in `/etc` and `/run`, then runs
`networkctl reload`. The reload reconfigures each changed link once, which
renews its DHCP lease. Static `Domains=` and Privateer's `~internal` route on
`wg0` are not touched. The edge role applies the same tasks on Linux edges.
Hosts under NetworkManager or ifupdown, and macOS edges, keep their network
manager's search domains.

Package installs are skipped in check mode, so the role reports a missing
logrotate/fail2ban package as a change there; this is what makes the release
precheck converge a host that lacks them.

## Key Files

- `ansible/collections/ansible_collections/frameworks/infra/roles/node_tuning/` - The role itself
- `ansible/playbooks/node_tuning.yml` - One-host playbook (used by edge standalone)
- `ansible/playbooks/cluster_os_update.yml` - Mutating upgrade + restart + reboot
- `cli/cmd/cluster_os_update.go` - `frameworks cluster os update [--check|--apply]`
- `cli/cmd/node_host_convergence.go` (`convergeNodeHost`) - Converges node_baseline then node_tuning on one host; `cluster provision` (`ensureNodeHosts`) and `cluster release apply` host convergence both call it
- `cli/pkg/provisioner/node_tuning.go` - Provisioner wrapping the role
- `ansible/collections/ansible_collections/frameworks/infra/roles/node_tuning/tasks/obsolete.yml` - Removes the host files of earlier releases
- `ansible/collections/ansible_collections/frameworks/infra/roles/edge/tasks/host_baseline.yml` - The edge host baseline inside the edge role
- `ansible/playbooks/edge_host_baseline.yml` - Runs only the edge host baseline (`sudo frameworks edge tune --write`)
- `cli/internal/hostbaseline/` - Reads node_tuning's defaults for the CLI (`edge tune`, the macOS edge compose file, the self-hosted plan)
- `cli/pkg/provisioner/host_baseline.go` - Host policy, the self-hosted host baseline plan and its local apply
- `docs/rfcs/cluster-os-update-drain.md` - Drain integration sequencing (follow-up)

## Cross-version contract

Targets Debian-family (Ubuntu 22.04, 24.04, 26.04 when released, Debian
bookworm). Achieved by:

- Every task gates on `ansible_facts.os_family == "Debian"`, never on
  `distribution_release`.
- All managed files are drop-ins under `.d/` directories: `/etc/apt/apt.conf.d/`,
  `/etc/needrestart/conf.d/`, `/etc/sysctl.d/`, `/etc/security/limits.d/`.
  Lex-sorted; only the apt and needrestart drop-ins use `zz-` prefixes to win the
  sort race (sysctl uses `90-`/`91-`, limits `10-`). The one exception is
  `chrony.conf`, written whole so no distro or DHCP source survives in it.
- `systemctl mask` for timer suppression — survives package reinstall and
  doesn't depend on a specific systemd version.

## Time sync (core profile)

YugabyteDB orders writes by hybrid time: a yb-tserver or yb-master aborts
(`hybrid_clock.cc ... Too big clock skew is detected`) once its own clock
trails the hybrid time a peer sent by more than `max_clock_skew_usec`
(500 ms), and `fail_on_out_of_range_clock_skew` keeps that fatal. The bound is
not raised; the clocks are kept inside it. On yuga-eu-1 (2026-12-09) Ubuntu's
default chrony configuration (four pools, `minsources 1`, a 3 s
`maxdistance`) lost its majority when its pool servers were marked
falsetickers, the clock ran 0.9 s away from yuga-eu-2/3, and yb-tserver aborted
85 times in ten minutes.

On core-profile hosts (every platform host; edges keep their own time sync)
`node_tuning` installs chrony, stops and masks any other time-sync daemon
(`systemd-timesyncd`, ntpd, ntpsec, openntpd) and writes the whole
`chrony.conf` (`/etc/chrony/chrony.conf` on Debian/Alpine, `/etc/chrony.conf`
on EL/Arch) from `templates/chrony.conf.j2`. `chronyd -p` validates the file
before it replaces the live one, and chrony restarts when it changed. The
`yugabyte` role includes the same tasks, so a database host converged by that
role alone gets the same file. The settings follow YugabyteDB's chrony guidance
(<https://docs.yugabyte.com/stable/deploy/manual-deployment/system-config/>);
where YugabyteDB is silent, chrony's documentation decides:

| Directive                                  | Why                                                                                                                                                                                                |
| ------------------------------------------ | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `server ... nts` × 4                       | `time.cloudflare.com`, `nts.netnod.se`, `ptbtime1.ptb.de`, `ptbtime4.ptb.de`: authenticated sources from three independent operators.                                                              |
| `server ntp{1,2,3}.hetzner.*`              | Only when `/sys/class/dmi/id/sys_vendor` is `Hetzner`: the provider's servers, one hop away (`node_tuning_chrony_provider_servers_by_vendor`).                                                     |
| `pool ntp.ubuntu.com`, `pool pool.ntp.org` | Up to three nearby NTP servers per pool. With `maxclockerror 50`, the default 1,024 s poll adds 51.2 ms of uncertainty. `maxpoll 8` caps the interval at 256 s, adding 12.8 ms.                    |
| `minpoll 4 maxpoll 4 maxdelay 0.1`         | YugabyteDB's per-server settings: poll every 16 s, drop measurements with a round trip over 100 ms.                                                                                                |
| `minsources 3`                             | The clock moves only while three sources agree; one falseticker cannot steer it. With fewer, chrony holds the clock on its drift estimate. YugabyteDB asks for at least 2, more with more sources. |
| `maxdistance 0.1`, `maxclockerror 50`      | YugabyteDB's values: reject a source whose root distance could hide an error near the skew bound.                                                                                                  |
| `authselectmode ignore`                    | NTS and plain sources count alike. Under the default `mix`, losing every NTS-KE connection would stop all clock updates while the plain sources still agree.                                       |
| `makestep 0.1 -1`                          | Step whenever the clock is more than 100 ms off, on a running host too, instead of slewing at up to 83 ms/s. See "Clock jumps on a running host" below.                                            |
| `leapsecmode slew`                         | Slew through a leap second; the kernel's default would step the clock back 1 s on every node.                                                                                                      |
| `rtcsync`                                  | The kernel copies system time to the RTC, so a reboot starts close to true time.                                                                                                                   |
| no `sourcedir`/`confdir`/`include`         | Distro pools, DHCP-announced servers (`/run/chrony-dhcp`) and `sources.d` files never join the selection outside these rules.                                                                      |

### Clock jumps on a running host

A cloud VM's clock can jump without chronyd noticing. On yuga-eu-2, a Hetzner
Cloud vServer with the `kvm-clock` clocksource, a host-side pause at
2026-12-18 07:48 left the guest clock 2.885 s behind true time; the
frequency moved from -4.9 to +5.7 ppm across the pause. chronyd's own jump
detection (`sched.c`) compares the realtime clock with its select timeout and
sees nothing when both stood still. chrony keeps at least `minsamples` (6)
samples per source in its regression (`regress.c`, `RGR_FindBestRegression`),
so until six post-jump samples had arrived (6 × 16 s) every source's estimate
mixed old and new offsets, sources disagreed with each other, all were
marked falsetickers ("Can't synchronise: no majority"), and the first source
was selected 90 s after the jump. With `makestep 0.1 3` used up at boot,
chronyd then slewed at up to 83 ms/s, and the clock trailed its peers by
more than 500 ms for another 23 s.
The tserver aborted 12 times while its clock trailed its peers' hybrid time.

`makestep 0.1 -1` steps at that selection instead. A forward step never
aborts a tserver. `HybridClock::NowWithError` aborts when the physical clock
reads more than `max_clock_skew_usec` below the highest hybrid time the node
issued or received, so a backward step past 500 ms aborts the stepped node,
but only a clock that already runs 500 ms ahead gets one, and every peer
receiving that clock's hybrid time aborts until it is corrected; stepping
ends that sooner than slewing does. A backward step under 500 ms is absorbed
by the hybrid clock's logical component. In the clknetsim simulation of the
incident (seven 16 s sources, three 256 s pool sources, `minsources 3`, 40
seeds per case), the clock stays outside 500 ms for these durations:

| Jump     | `makestep 0.1 3` (mean / max) | `makestep 0.1 -1` (mean / max) |
| -------- | ----------------------------- | ------------------------------ |
| −2.885 s | 106 s / 125 s                 | 83 s / 97 s                    |
| +2.885 s | 77 s / 120 s                  | 66 s / 91 s                    |
| ±1 s     | 26 s / 91 s                   | 22 s / 85 s                    |
| −10 s    | 208 s / 218 s                 | 94 s / 104 s                   |
| +10 s    | 169 s / 198 s                 | 55 s / 84 s                    |

No chrony setting removes the first part. Lowering `minsamples` to 4 made
a 0.8 s jump take twice as long to correct, and `maxsamples` of 8 or less
doubles to quadruples the steady-state error. YugabyteDB's only alternative,
`fail_on_out_of_range_clock_skew=false`, keeps the node serving reads at a
time up to the jump in the past, and stays off.

A restarted chronyd steps a running host only when its clock is already more
than 100 ms off. The role's verify tasks assert that the file is the managed one and that
`chronyc -N sources` lists the NTS servers, which proves chronyd runs it.

Detection: `frameworks cluster doctor` has a **Clock Sync** section with one
check per platform host. It reads `chronyc tracking` and `chronyc sources`
over SSH and, on YugabyteDB nodes, the tserver's `hybrid_clock_skew`. It fails
a host where chrony is missing or unsynchronised, where the clock error
(`|offset| + root delay/2 + root dispersion`) or the hybrid clock skew
reaches 250 ms (half the abort bound, since two hosts can err in opposite
directions), and reports a host degraded past 50 ms, with fewer than three
selectable sources, or with falsetickers, which also fails the check. The alert rules
`HostClockErrorHigh` (`node_timex_maxerror_seconds` over 250 ms for 5 min, platform hosts only)
and `YugabyteClockSkewHigh` (`hybrid_clock_skew` over 200 ms warning, 400 ms
critical) page before a tserver aborts; `HostClockNotSynchronised` still
warns at 50 ms of offset.

Edges keep their owner's time daemon. `systemd-timesyncd` polls every 34 minutes
at most, so the kernel's error bound on a healthy edge climbs to about 1 s
between polls and says nothing about its clock. Only `HostClockNotSynchronised`
covers edges: 50 ms of offset, or a clock the kernel marks unsynchronised.

## Carve-out: YugabyteDB

The `yugabyte` role keeps its own DB-specific sysctl + limits
(`roles/yugabyte/templates/sysctl.conf.j2`, `limits.conf.j2`,
`tasks/configure.yml`). These set `vm.swappiness=0` (vs node_tuning's
`10`), `vm.max_map_count=262144`, disable Transparent Huge Pages, and
write yugabyte-user-scoped `nofile=1048576 + nproc=12000`. These are
database-tuning values keyed to YugabyteDB's specific behavior, not
general OS tuning — they intentionally live with the role that owns them
and override the node_tuning baseline on yugabyte hosts.

## Carve-out: Redis / Valkey

The `redis` role writes `/etc/sysctl.d/92-frameworks-redis.conf` with
`vm.overcommit_memory = 1` and applies it at runtime on every host where it
installs a Redis or Valkey server (not on Sentinel-only tasks). Valkey forks
for each background save and each full replica resync; under the kernel's
heuristic overcommit (`0`) that fork can fail whenever free memory is below the
dataset size, although copy-on-write touches little of it. The setting is
host-wide, so co-located services on a Redis host run with it too.

## Gotchas

- **Release-pinned packages never move in `cluster os update`.** The
  ClickHouse role installs `clickhouse-client`, `clickhouse-common-static`
  and `clickhouse-server` at the release's version and holds them
  (`dpkg --set-selections hold`); only that role's own install may change
  them. Before upgrading, the playbook simulates the same `apt-get` run and
  fails when it would install or remove a held package or one of
  `os_update_pinned_packages`, which also covers a host provisioned before
  the holds existed. The fix is `cluster release apply` (or `cluster
provision` for that service), never an OS update.
- **The C library's upstream version never moves in `cluster os update`.**
  PostgreSQL records `gnu_get_libc_version()` as the version of every libc
  collation, and text indexes under one are ordered by that glibc's rules; after
  a change, lookups can miss rows and unique indexes can admit duplicates until
  the indexes are rebuilt. The playbook refuses an upgrade whose simulation
  moves `libc6` to another upstream version (point releases such as
  `2.39-0ubuntu8.8 -> 2.39-0ubuntu8.9` pass), and check mode calls out such a
  transaction on Debian and Arch hosts alike. Arch hosts are not upgraded by
  apply mode, so a manual `pacman -Syu` there moves glibc with no guard;
  `cluster doctor` (Postgres collation versions) names each database whose
  recorded collation version no longer matches the host, with its `REINDEX
DATABASE` and `ALTER DATABASE ... REFRESH COLLATION VERSION` statements.
- **`needrestart` controls needrestart, not maintainer scripts.** Some
  packages restart their own services in `postinst`. We accept that
  limit; the primary defense is "no background upgrades", and
  operator-driven upgrades happen in a maintenance window where restarts
  are expected.
- **`/var/run/reboot-required` comes from `update-notifier-common`.**
  `node_tuning` installs that package so kernel/security updates expose the
  reboot signal consumed by `cluster os update`.
- **Edge profile applies BBR system-wide.** If you mix non-video TCP
  workloads on an edge node, BBR may behave differently than CUBIC
  — this is acceptable for our edge topology (edge nodes do video only)
  but worth knowing.
- **The lock file at `/var/lib/frameworks/locks/os_update.lock` is left
  behind if the SSH session drops mid-`cluster os update`.** The next run
  fails closed and prints the lock owner. Remove it only after checking that
  no update run is still active on the host.
- **`cluster os update --check` will not flag updates without `--refresh`
  if apt lists are stale.** Document operator practice: run with
  `--refresh` weekly, without it for quick spot-checks.

## Multicast name resolution

On systemd hosts, `node_tuning_disable_multicast_resolution` defaults to true.
The role owns `resolved.conf.d/70-frameworks-unicast.conf`, setting `LLMNR=no`
and `MulticastDNS=no`. A policy change restarts an already running
`systemd-resolved`; it does not enable an absent or disabled resolver. Setting
the option false removes only this managed drop-in.

Edges get this policy, with the rest of the host baseline, from the edge role
(see Edge host baseline below). `edge_keep_local_discovery: true`
(`--keep-local-discovery`) keeps LLMNR and mDNS on an edge that needs them. A
host without systemd-resolved gets no resolver change.

## Recursive DNS

`node_tuning` configures running systemd-resolved instances on cluster hosts
and managed Linux edges. Self-hosted edges retain their upstreams unless their
inventory specifies `dns`. Component updates, `edge tune` and the advisory
`--host-baseline=check` mode leave upstreams alone.

The role writes `/etc/systemd/resolved.conf.d/95-frameworks-dns.conf`.
By default it sets only `FallbackDNS=` to Cloudflare and Google
(1.1.1.1, 8.8.8.8, 1.0.0.1, 8.8.4.4). This preserves the host's default
link and private zones served by DHCP nameservers. Staging depends on
these names for cross-cell media pulls. Fallback servers cover a host
without configured DNS. A configured server that times out needs a
working replacement.

An explicit upstream policy sets `DNS=` and the root route `~.`, which
takes precedence over ordinary DHCP defaults. More specific routes such
as Privateer's `~internal` on wg0 still win. A resolver restart replays the
active Privateer routing unit and verifies the link, server and default-route
setting.

Use `dns` on a cluster host or edge node for exceptions. A custom `servers`
list replaces both upstream lists. Supply `fallback_servers` explicitly if
needed. The CLI accepts unicast addresses and the public names `cloudflare`,
`google` and `quad9`. It validates distinct addresses after expansion.
The optional `interface` also applies the servers to a dedicated networkd
profile with an exact Name match. An existing managed per-link drop-in
retains its upstreams until inventory supplies an override. Ambiguous
profiles fail closed. The CLI still reads candidate-era edge sidecars
and rejects conflicting sources.

Check mode probes each explicit upstream without writing. Apply verifies
an uncached root NS lookup, including a link-specific query for a dedicated
profile. If activation or verification fails, the module restores the prior
file and resolver settings. It never reloads networkd.

## Edge host baseline

node_tuning's defaults are the only source of the host baseline values. The
edge role applies the edge profile from them on every `edge provision`, `edge
deploy` and `cluster nodes add` (`roles/edge/tasks/host_baseline.yml`): the
obsolete files of earlier releases, the `90-`/`91-` sysctl drop-ins with the
targeted runtime apply, the limits file and the resolver policy, tagged
`install`, `configure` and `host_baseline`. The CLI reads the same defaults
(`cli/internal/hostbaseline`) for `frameworks edge tune`, for the macOS edge
compose file's VM sysctls and `edge-tuning` oneshot, and for the self-hosted
plan; a parity test fails when any of them carries its own value.

A host baseline change never interrupts media. None of these tasks notifies a
MistServer, Caddy or edge container handler; the only service restarted is a
running systemd-resolved when the resolver policy changes. When the edge
role's check-mode precheck reports only host baseline tasks, the rollout plan
says `host baseline drift only: N change(s); applies without interrupting
media (no drain, no MistServer/Caddy/Helmsman restart, no container
recreate)` and applies without a drain. On macOS a change to the `edge-tuning`
oneshot alone does not recreate the edge container.

**Obsolete files.** `node_tuning_obsolete_files` lists every host file an
earlier release wrote: the `edge tune` files (`/etc/sysctl.d/frameworks-edge.conf`,
`/etc/security/limits.d/frameworks-edge.conf`), the old `10-`/`20-` sysctl
names, and the host profile's drop-in, units, helper and spool directories.
`tasks/obsolete.yml` stops and disables a listed unit, then removes every
entry. An `edge tune` file whose content differs from every version the CLI
wrote (`node_tuning_obsolete_preserve_modified`) is copied to
`<path>.frameworks-bak` first, so an operator's additions survive; systemd
only reads `*.conf`, so the backup is inert.

**Host policy.** `edge_host_policy` is `managed` for a platform-managed edge
(`edge provision` from the platform persona or a manifest, `cluster nodes
add`) and `selfhosted` otherwise (`edge deploy`, `edge provision` by a
self-hosting operator). The fleet OS policy (apt policy, needrestart, timers,
snapd) runs only on `managed` hosts. On a self-hosted host the CLI first
shows the plan: each file with its content (create, update or unchanged), each
running sysctl that changes (from → to), the obsolete files to remove and
their backups, the services restarted (only systemd-resolved) and any later
sysctl.d file that overrides a baseline key. It applies after one
confirmation; `--yes` confirms in advance and a non-interactive run without
`--yes` stops. `--host-baseline=check` shows the plan and leaves the host as
it is (`edge_host_baseline: check`).

**Self-hosted operators.** `frameworks edge tune` prints the plan for the
machine it runs on; `sudo frameworks edge tune --write` applies it through
`ansible/playbooks/edge_host_baseline.yml` over a local connection, the same
tasks `edge provision` runs. `edge init`/enroll on Linux warns until the
baseline is applied. On macOS `edge tune` prints the native-mode commands with
node_tuning's values; container mode needs nothing.

**Drift.** `frameworks cluster doctor` reports drift and never fixes it: the
`Source-port range on <host>` and `Listeners on <host>` checks cover every
edge (a Linux container edge uses host networking, so its source-port range is
the host's) and name the fix: `frameworks edge provision --manifest
<edge.yaml>` for managed edges, `sudo frameworks edge tune --write` on a
self-hosted edge, `frameworks cluster provision` for platform hosts. The stack
scenario `110-edge-host-baseline.sh` checks every provisioned edge's running
sysctls, obsolete files and multicast listeners against node_tuning's
defaults.

## Boot units

On a networkd host without netplan, the role adds a
`systemd-networkd-wait-online.service` drop-in that waits for any routable
link (`--any`). A managed link without carrier, such as an unplugged second
NIC, otherwise makes the unit time out at every boot and stay failed while
everything ordered after `network-online.target` waits for it. Netplan hosts
keep the generated `10-netplan.conf`, which names the required links. A failed
run is repeated once the drop-in is installed.

On cloud-init hosts the role limits network updates to a new instance's first
boot (`/etc/cloud/cloud.cfg.d/99-frameworks-network-updates.cfg`) and removes
the hotplug udev rule. That rule matches the provider's MAC prefix, so a Docker
veth with a random MAC under it ran the hook, which found no such NIC in the
metadata and left `cloud-init-hotplugd.service` failed. A failed hotplug run is
cleared.

Molecule starts a real resolver with multicast enabled before convergence and
checks the actual TCP/UDP listeners for ports 5353/5355 afterwards. Host
rollouts still use the supported provision/update flow and a subsequent runtime
doctor check. A repository change does not establish that existing production
hosts have converged.
