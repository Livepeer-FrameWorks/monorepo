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
        └─► limits       (10-frameworks-baseline)
                                                       │
                                                       ▼
                                              frameworks cluster os update --apply
                                                       │
                                                       ▼
                                              per-host (serial=1 by default):
                                                lock → apt update → apt upgrade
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
policy. The runtime sysctl check skips a key that a drop-in sorting after
`90-frameworks-baseline.conf` (or `/etc/sysctl.conf`) sets: that key belongs to
the role writing the later file (Yugabyte, Redis).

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
- `cli/pkg/provisioner/node_tuning_role.go` - One-host helper used by `EdgeProvisioner`
- `docs/rfcs/cluster-os-update-drain.md` - Drain integration sequencing (follow-up)

## Cross-version contract

Targets Debian-family (Ubuntu 22.04, 24.04, 26.04 when released, Debian
bookworm). Achieved by:

- Every task gates on `ansible_facts.os_family == "Debian"`, never on
  `distribution_release`.
- All managed files are drop-ins under `.d/` directories: `/etc/apt/apt.conf.d/`,
  `/etc/needrestart/conf.d/`, `/etc/sysctl.d/`, `/etc/security/limits.d/`.
  Lex-sorted; only the apt and needrestart drop-ins use `zz-` prefixes to win the
  sort race (sysctl uses `90-`/`91-`, limits `10-`).
- `systemctl mask` for timer suppression — survives package reinstall and
  doesn't depend on a specific systemd version.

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
the option false removes only this managed drop-in. Normal unicast DNS remains
configured through the host's existing resolver inputs.

Edges converge through the edge role's drift check, which does not cover a
separate node_tuning run, so the edge role includes this policy (and the boot
unit policies below) from node_tuning itself.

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
