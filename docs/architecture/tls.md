# TLS Architecture

FrameWorks uses two certificate systems:

| System      | Issuer                    | Trust anchor                    | Distribution                                                                                          | Primary use                                       |
| ----------- | ------------------------- | ------------------------------- | ----------------------------------------------------------------------------------------------------- | ------------------------------------------------- |
| Internal CA | Navigator internal CA     | FrameWorks root/intermediate CA | Privateer writes `/etc/frameworks/pki/ca.crt` and `/etc/frameworks/pki/services/<service>/{cert,key}` | Service-to-service gRPC on the private network    |
| Public ACME | Navigator via lego DNS-01 | Web PKI                         | Navigator stores ACME bundles and publishes them to Caddy or Foghorn                                  | Public HTTPS and Foghorn's external gRPC listener |

There is no separate "mesh TLS" tier. Mesh traffic uses the internal CA. Public
traffic uses ACME. Authentication is token-over-TLS (`SERVICE_TOKEN`, JWT, or
enrollment tokens). The one transport client-certificate check is Foghorn
federation's PeerChannel, which binds a peer's claimed cluster to its node
identity (see "Service identity in internal leaves"). The WireGuard substrate
that carries this traffic is documented in `privateer-mesh.md`.

## Service identity in internal leaves

Navigator issues each node's service leaf with a URI SAN
`spiffe://frameworks.internal/node/<node_id>/service/<service_type>` and both the
server-auth and client-auth EKUs (`pkg/grpcutil/service_identity.go`). The
bootstrap leaf `frameworks cluster provision` signs before Navigator runs carries
the same identity, with the manifest host name as the node ID. A stored
leaf without that identity is reissued at the next `IssueInternalCert`, so every
node carries one within a Privateer sync after Navigator upgrades. The SAN names
the node, not a cluster: services are registered under the host's
infrastructure cluster, and which media clusters a node's Foghorn serves comes
from Quartermaster's service-cluster assignments. Foghorn's internal listener
requests but does not require a client certificate, so callers without one
(Commodore, relay) are unaffected; Foghorn's federation pool presents its own
leaf. See `federation.md` for how PeerChannel verifies it.

## Internal Certificate Distribution

Privateer uses two distinct credentials during internal certificate renewal:

- `SERVICE_TOKEN` authenticates Privateer's gRPC transports to Quartermaster and
  Navigator.
- A node- and cluster-bound `cert_sync` bootstrap token authorizes Navigator to
  issue a particular node's service leaves. Privateer mints this credential from
  Quartermaster and sends it in each `IssueInternalCert` request.

`SERVICE_TOKEN` is the same on every machine, so both sides also check where the
request comes from (`node-enrollment.md`, "Who can change a machine's identity"):

- Quartermaster makes a `cert_sync` token only for the machine at whose recorded
  mesh address the call arrives, or for a platform operator's login. The token
  lives 30 days at most and stores that address in `expected_ip`. Services can
  bind a token to no other purpose.
- Navigator compares the address of its own caller with the node's recorded mesh
  address on every `IssueInternalCert`, whichever token it carries and also when
  it returns a stored leaf. It then checks the node's service list. Loopback is
  refused: the agent on Navigator's host connects to that host's mesh address.

Navigator counts these refusals in
`navigator_internal_certificate_refusals_total{reason}` (`wrong_address`,
`unlisted_service`). Their text contains none of the phrases after which
Privateer replaces its token, because a new token does not change the answer.

Internal service leaves are valid for 72 hours and Privateer renews them inside
the final 36 hours. Privateer asks Navigator on every certificate sync, and
Navigator returns the stored leaf until 36 hours or less remain, then issues a
new one and logs `Issued internal service certificate` with the reason.
Privateer writes a leaf's files only when Navigator's answer differs from them
and logs `Installed internal service certificate`, so an unchanged answer
does not make services reload the leaf or reconnect their clients. Runtime-minted issuance tokens are valid for 30 days;
Privateer refreshes them with seven days remaining. If Navigator rejects an
issuance token (including an operator-provided token whose expiry is unknown),
Privateer mints a replacement and retries that issuance once immediately. A
failed proactive refresh does not discard a token that is still valid.

Each leaf directory `/etc/frameworks/pki/services/<service>/` has two writers:
Privateer at runtime and the `go_service` Ansible role when it installs a
bootstrap pair. Both take an exclusive `flock` on the directory itself before
swapping `tls.crt` and `tls.key`, so a reader never sees a cert from one writer
with a key from the other, and no lock file is left in the PKI tree.

Three consecutive certificate-sync failures make Privateer's `internal_pki`
health check unhealthy and return HTTP 503 from its health endpoint. The
`privateer_internal_cert_sync_operations_total{status}` and
`privateer_internal_cert_issue_token_refreshes_total{reason}` metrics expose the
same lifecycle. `frameworks cluster doctor` probes Privateer on every effective
backend host, and cluster snapshots report each leaf's validity window and
certificate/key match state.

### Operator CLI trust roots

The CLI reaches internal gRPC services through SSH tunnels or the mesh and
verifies their leaves against the internal CA. It takes the roots from the first
source that is set:

1. The context's `tls_ca_cert` file.
2. The manifest's `internal_ca_bundle`: a committed, plain-text PEM file next to
   `cluster.yaml` with the root and intermediate certificates only. Reading it
   needs no age key.
3. The `NAVIGATOR_INTERNAL_CA_ROOT_CERT_*` and
   `NAVIGATOR_INTERNAL_CA_INTERMEDIATE_CERT_*` values in the manifest's
   SOPS-encrypted shared env. Only the certificates are read; the intermediate
   private key is not needed to verify.

Operator-session commands (the gated `cluster diagnose` commands, the operations
reports, `asset`, `storage audit`, `tenant export`) send only the operator JWT.
Reading roots from the shared env does not put the service token on their calls.

The CLI refuses an `internal_ca_bundle` that contains anything but `CERTIFICATE`
blocks, so the intermediate key cannot be committed through it.
`frameworks cluster secrets write-internal-ca-bundle` writes the file from the
shared env, `frameworks cluster provision` rewrites it in a local checkout when
the deployed CA differs, and `frameworks cluster doctor` compares it with the
`/etc/frameworks/pki/ca.crt` Privateer wrote on each platform host.

## Listener Policy

All gRPC services except Foghorn serve a single internal-CA listener. Their
certificate ServerName is the logical service name, for example
`decklog.internal` or `quartermaster.internal`.

Foghorn is the exception because it is both an internal control-plane service and
the public edge authority:

| Listener | Provisioned bind              | Certificate           | ServerName                 | Audience                                                                 |
| -------- | ----------------------------- | --------------------- | -------------------------- | ------------------------------------------------------------------------ |
| Internal | loopback + WireGuard `:18019` | Internal CA           | `foghorn.internal`         | Commodore control RPCs, Foghorn federation, HA relay, and gRPC health    |
| External | every interface `:18029`      | ACME cluster wildcard | `foghorn.<cluster>.<root>` | Helmsman control streams and the narrow edge bootstrap `PreRegisterEdge` |

The external listener must not serve the internal leaf. If Navigator cannot
provide a cluster wildcard bundle in production, Foghorn fails startup.

The network observer is an internal HTTP service rather than a gRPC one. It serves
its API on an internal-CA HTTPS listener (`:18034`, ServerName
`network-observer.internal`), and its plain `:18024` listener then answers only health
and readiness probes. Bridge dials it at its aggregator-region mesh alias and verifies
that ServerName, as for gRPC clients. The observer has no public certificate; external
probers reach it through Bridge.

A service deployed in Docker mode reads the same paths: the `compose_stack` role
bootstraps the CA bundle and leaf as `go_service` does, mounts their directories
(`/etc/frameworks/pki`) read-only at the same path so Privateer's renewals reach the
container, and adds the container to the host's `frameworks` group, which may read the
leaf key.

### Listener binds

Every listener on a platform host binds loopback and the host's WireGuard address, or
loopback alone. Its callers are on loopback (the host's native reverse proxy, the local
vmagent, the rollout gate, the CLI's SSH sessions) or on the mesh (a docker-mode proxy,
which reaches local services on the WireGuard address rather than the Docker gateway, the
peers' proxy backups, gRPC and database clients at `<host>.internal` or
`<service>.internal`, replication and Raft peers, and Quartermaster's health probes).
A listener on the LAN or public interface would bypass the reverse proxy's TLS and
client-IP headers, and the platform does not rely on a host firewall to close it. The only
public listeners are the reverse proxy's 80 and 443, Foghorn's external gRPC listener,
which edges outside the mesh dial, the WireGuard UDP port, SSH, and an edge's media
ports (RTMP, SRT, WebRTC, RTSP and DTSC; edges do not join the mesh). An edge's
MistController API, MistServer HTTP, Helmsman and vmagent listen on loopback.

Edge listeners, with every off-host caller:

| Listener                      | Bind            | Callers                                                                                                                                                                                                                                                                                                            |
| ----------------------------- | --------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| Caddy 80 / 443 (TCP and QUIC) | every interface | Viewers and players (HLS, DASH, WHEP/WHIP signalling, progressive, WebSocket outputs under `/view`); peer Helmsmans' artifact relay reads and another node's clip source reads (`/view`, Foghorn's `source_base_url`); Foghorn's activation probe; Cloudflare's edge-pool monitor (`https://<edge domain>/health`) |
| MistServer RTMP 1935          | every interface | Publishers (RTMP ingest), RTMP viewers                                                                                                                                                                                                                                                                             |
| MistServer RTSP 5554          | every interface | RTSP viewers                                                                                                                                                                                                                                                                                                       |
| MistServer DTSC 4200          | every interface | Peer edges' Mist pulling a stream (`dtsc://<edge host>:4200`, from Foghorn's `STREAM_SOURCE` answer, same cell and cross-cell over the internet), DTSC viewers                                                                                                                                                     |
| MistServer SRT 8889/udp       | every interface | Publishers (SRT ingest), SRT viewers                                                                                                                                                                                                                                                                               |
| MistServer WebRTC 18203/udp   | every interface | WebRTC media for viewers and WHIP publishers (signalling goes through Caddy)                                                                                                                                                                                                                                       |
| MistServer HTTP 8080          | loopback        | Caddy, Helmsman (`MISTSERVER_HTTP_URL`), `frameworks edge diagnose`                                                                                                                                                                                                                                                |
| MistController API 4242       | loopback        | Helmsman, the edge vmagent, the CLI over SSH                                                                                                                                                                                                                                                                       |
| Helmsman 18007 / 18017        | loopback        | Caddy (`/_mist`, `/health`, `/internal/artifact`) and Mist triggers on 18007; the local management API on 18017 (changes need the local secret)                                                                                                                                                                    |

On 18017, `POST /node/mode`, `POST` and `DELETE /prometheus/nodes` and
`POST /triggers/wal/replay` need the edge's local secret as an `Authorization: Bearer`
header: the content of `local-auth` in Helmsman's state directory (`/var/lib/frameworks/helmsman`,
`/data/state` in the container, `var/lib/frameworks/helmsman` under `/usr/local` or `~/.local`
on macOS). `frameworks edge mode` and the drain in `edge provision` read it there as root,
through `sudo -n`, or inside the container. The reading routes, health and metrics need nothing;
`/mist/streams` shows a stream's source without credentials or path. Mist's trigger calls on
18007 have their own token, see [Mist trigger contract](mist-trigger-contract.md#who-may-call-a-trigger-handler).

The media listeners stay public because their callers have no other path: edges are not on
the mesh, so a peer edge in another cell pulls DTSC from the source edge's public address,
and media clients speak the protocol directly. Each connection is authorized by MistServer
triggers that Helmsman answers through Foghorn and that fail closed when Foghorn is
unreachable (`onfail: deny`): `USER_NEW` admits every viewer connection on every output,
DTSC included (a peer's accepted origin pull is admitted as that pull, everything else as a
viewer under the stream's playback policy; same-cell pulls of a recording's source and
authenticated `/source` answers carry their pull's `fwsrc` credential too, see
[federation.md](federation.md#addresses-between-media-nodes)), and `PUSH_REWRITE` admits an incoming push only
with a valid stream key over an ingest protocol (RTMP, SRT, WHIP, HTTP Matroska). No Caddy route
reaches Helmsman's Mist trigger handlers, and Helmsman refuses a trigger request that carries
a reverse proxy's forwarding headers: Helmsman forwards each trigger to Foghorn as the node's
own, so only the local MistServer may send one. The HTTP
connector binds loopback because every HTTP caller goes through Caddy's TLS; a plain-HTTP
listener on the public interface would bypass it. Node-to-node HTTP (artifact peer relay
reads with their grant, clip source reads, Foghorn's activation probe) goes through
`pkg/noderelay`, which refuses a plain `http://` URL before connecting, and Foghorn never
names a plain-HTTP relay origin as a peer. Helmsman sets the HTTP connector's
`interface` when it reconciles Mist's protocols, on native and container edges alike, so an
existing edge moves to loopback on its next config reconcile; a container edge on Docker
Desktop publishes only the public set.

| Listener                                                                  | Bind                                                                                                                                                                                                    | Set by                                                                                         |
| ------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | ---------------------------------------------------------------------------------------------- |
| Every FrameWorks Go service's HTTP, gRPC, metrics and internal HTTPS port | loopback + WireGuard                                                                                                                                                                                    | `BIND_ADDRS` (`pkg/config` `ListenAddrs`, `pkg/server` `RunSpec.BindAddrs`), with FreeBind     |
| Foghorn external gRPC `:18029`                                            | every interface                                                                                                                                                                                         | `AllInterfaces` on the listener                                                                |
| Foghorn internal HTTP `:18027`                                            | loopback                                                                                                                                                                                                | `FOGHORN_INTERNAL_HTTP_BIND_ADDR`                                                              |
| Privateer DNS `:53`                                                       | loopback                                                                                                                                                                                                | `privateer.socket`                                                                             |
| Livepeer gateway HTTP / CLI                                               | loopback (Docker: HTTP published on loopback + WireGuard, CLI on loopback)                                                                                                                              | `http_addr`, `cli_addr`                                                                        |
| Livepeer signer HTTP                                                      | WireGuard (the rollout gate and vmagent probe it there)                                                                                                                                                 | `http_addr`                                                                                    |
| PostgreSQL                                                                | loopback + WireGuard; HBA admits password logins from the mesh CIDR                                                                                                                                     | `postgres_listen_addresses`, `postgres_hba_mesh_cidr`                                          |
| YugabyteDB master/tserver RPC, web UIs and YSQL                           | WireGuard (YSQL takes one address; node-local admin clients connect there, `fw_ysql_host`); HBA admits password logins from the mesh CIDR, and the built-in superusers only from the node's own address | `yugabyte_node_address`, `yugabyte_hba_client_cidr`                                            |
| YugabyteDB YCQL                                                           | loopback                                                                                                                                                                                                | `tserver.conf.j2`                                                                              |
| ClickHouse server ports, Keeper client and Raft ports                     | loopback + WireGuard (authentication: see ClickHouse authentication below)                                                                                                                              | `clickhouse_listen_hosts` (`listen_host`, `interserver_listen_host`)                           |
| Redis / Valkey and Sentinel                                               | loopback + WireGuard                                                                                                                                                                                    | `bind`                                                                                         |
| Kafka broker and controller listeners                                     | WireGuard (Kafka needs a distinct port per listener; local tools dial the WireGuard address); SASL only, see Kafka Authentication                                                                       | `kafka_bind_host`                                                                              |
| Kafka and MirrorMaker JMX                                                 | none (remote JMX agent off; MirrorMaker's in-process exporter on loopback)                                                                                                                              | `KAFKA_JMX_OPTS` in the units                                                                  |
| VictoriaMetrics, vmauth, Alertmanager                                     | loopback + WireGuard; every address requires basic auth (`/health` on VictoriaMetrics stays open); vmauth's vmagent credential reaches only `/api/v1/write`                                             | `prometheus_stack_listen_addrs`, `VICTORIAMETRICS_AUTH_PASSWORD`, `ALERTMANAGER_AUTH_PASSWORD` |
| vmagent, vmalert, Prometheus, node_exporter                               | loopback                                                                                                                                                                                                | `prometheus_stack` templates                                                                   |
| nginx plain-HTTP site copies `:18090`                                     | loopback                                                                                                                                                                                                | `nginx_http_bind_address`                                                                      |
| Docker-mode services, Listmonk, Chatwoot                                  | published on loopback + WireGuard (Foghorn external gRPC on every interface)                                                                                                                            | `composePublishAddrs`                                                                          |

Docker's forwarding rules sit ahead of the host firewall, so a port published without an
address answers on every interface; Compose-deployed services therefore publish each
listener on explicit addresses while the container itself binds every interface of its
own network namespace (it gets no `BIND_ADDRS`). A container reaches the host's PostgreSQL
and Redis on the WireGuard address, since neither listens on the Docker gateway.

### ClickHouse authentication

A mesh peer reaching ClickHouse's ports gets nothing without credentials:

- **Users.** `frameworks` and `frameworks_analytics` carry `CLICKHOUSE_PASSWORD` and
  `CLICKHOUSE_ANALYTICS_PASSWORD` and log in only from loopback, the mesh CIDR and
  `172.16.0.0/12` (the host's own Docker bridges; WireGuard admits a peer only from its
  mesh address, so a peer cannot present a bridge address). `default` is loopback-only
  with `CLICKHOUSE_PASSWORD`; `readonly` exists only when `CLICKHOUSE_READONLY_PASSWORD`
  is set.
- **Keeper.** Servers authenticate with a digest identity, and ClickHouse creates every
  Keeper node with that identity's ACL. After every server holds the identity, the role
  walks the tree and gives each node still open (an empty ACL or `world:anyone`: nodes
  created before the identity, and Keeper's root) the identity's ACL; Keeper's own `/keeper` subtree is
  left as Keeper keeps it. `reconfig` is off (membership comes from
  `raft_configuration`), and the four-letter words are limited to status reads
  (`clickhouse_keeper_four_letter_words`).
- **Interserver.** Replicas fetch parts with `interserver_http_credentials` and refuse a
  request without them.

The interserver password and the Keeper identity derive from `CLICKHOUSE_CLUSTER_SECRET`
(`frameworks cluster secrets generate-clickhouse-auth`), which only the CLI holds; it is
never rendered into a service env. Both are config.d drop-ins the server reloads without
a restart. An existing cluster that has not activated them converges with them staged
under `/etc/clickhouse-server/frameworks-auth/`, then the CLI installs them on every
server at once (accepting requests without interserver credentials for that moment) and
converges each node again to enforce them. Turning them on one server at a time would
let a server with the identity create Keeper nodes the others cannot read. A fresh cluster
starts enforced. Rotating `CLICKHOUSE_CLUSTER_SECRET` on a running cluster is not
supported: the nodes it already protects keep the old identity's ACL.

The WireGuard address exists only once Privateer brings `wg0` up. Go services bind it with
FreeBind, and the Privateer role sets `net.ipv4.ip_nonlocal_bind` and
`net.ipv6.ip_nonlocal_bind` on every mesh host, so PostgreSQL, Kafka, YugabyteDB,
ClickHouse, Redis and the metrics stack bind it at boot and accept once the mesh is up.

A host image's stock `mistserver.service`, which runs every Mist connector on every
interface, is stopped and masked on every host by `node_baseline`; MistServer runs only as
an edge's `frameworks-mistserver` unit. `frameworks cluster doctor` lists, per host, every
listener bound to every interface outside the public set (SSH, the reverse proxy's 80/443
on a proxy host, Foghorn's 18029 on a Foghorn host, the WireGuard port), so an exposure
does not go unnoticed. It audits every node of the edge manifest the same way against the
edge's public set: SSH, Caddy's 80/443 (TCP and QUIC), and the RTMP, RTSP, DTSC, SRT and
WebRTC ports the edge's MistServer config sets. MistOutWebRTC's outgoing sessions bind an
ephemeral UDP port, so a MistOutWebRTC UDP socket inside the host's
`net.ipv4.ip_local_port_range` is allowed too; Mist has no WebRTC port range of its own.

A host without a WireGuard address binds loopback alone. That is a single-host cluster:
`cluster provision` refuses a manifest of more than one host without Privateer, since its
hosts could not reach each other's services.

Public HTTP remains a Caddy concern unless a service explicitly owns an HTTP
endpoint. Foghorn's viewer redirect and MistServer pull-routing surfaces are
separate from the gRPC split.

## Client Authority

gRPC clients construct an explicit dial tuple: address, ServerName, CA material,
and insecure policy. The address is the network route; the ServerName is the TLS
identity. These are not interchangeable, and the ServerName must name the
certificate the dialed endpoint actually serves, not the service's usual internal
name. A client dialing a public media FQDN such as
`foghorn.media-eu-1.frameworks.network` verifies that FQDN against the Web PKI; it
must not carry `foghorn.internal` over from an internal-listener config. A client
dialing a raw WireGuard address or IP still needs the ServerName that appears in
the certificate's SANs, because the address itself carries no identity. This is
why the tuple belongs to endpoint resolution rather than to a process-level
default.

Helmsman's control stream follows the same rule when it fails over between the
Foghorn instances of its cell. `FOGHORN_CONTROL_ADDR` lists the instances (or
names one host that resolves to all of them); Helmsman resolves each entry before
every dial and dials the resolved addresses one by one, but the ServerName and
the `:authority` stay those of the configured entry, never the resolved IP.

`pkg/grpcutil.ClientTLS` enforces the tuple. When a custom CA path or inline CA
PEM is configured it requires a non-empty ServerName (or `DefaultServerName`) and
fails closed otherwise; custom CA material is appended to the system pool, so a
client configured with the internal CA still verifies public certificates
normally. Client packages in `pkg/clients/` export canonical service names but do
not read environment variables. Entrypoints read environment and pass fully
specified client config.

`GRPC_TLS_SERVER_NAME` is not a process-wide runtime knob. Multi-client services
such as Bridge must pass one ServerName per downstream client.

`GRPC_ALLOW_INSECURE` is not a production option: both `ServerTLS` and
`ClientTLS` return an error when it is set and `config.IsProduction()` is true.
Transport TLS is therefore mandatory in production even though the helpers accept
a plaintext mode for dev and test. It admits plaintext only where no TLS material
is configured: a client with `GRPC_TLS_CA_PATH` verifies its servers with it, and a
listener with a leaf serves it.

The compose environments (`docker-compose.yml`, and the stack overlay) run internal
gRPC on an internal CA as production does. The one-shot `internal-pki` service
(`scripts/internalpki`) keeps a root and intermediate in the `internal_pki_ca`
volume and writes `ca.crt` and one leaf per gRPC server into the `internal_pki`
volume, in Privateer's layout (`/etc/frameworks/pki/ca.crt`,
`/etc/frameworks/pki/services/<name>/tls.{crt,key}`). Each leaf carries the
`<service>.internal` DNS name and the URI SAN of the node and service it is issued
to. Every Go service mounts that volume read-only with `GRPC_TLS_CA_PATH`, and every
gRPC server also its leaf. The Foghorn leaves name the `NODE_ID` of the Foghorns
that mount them (`central-node-1` for cell A's pair, `us-node-1` for cell B's), so
federation between the compose cells authenticates each PeerChannel through
Quartermaster's cluster assignments exactly as between production cells.
`scripts/stack/test_compose_internal_tls.py` (run by `make test-stack-lib`) checks
the rendered compose configuration for this.

Bridge is not a general Foghorn client. Its only permitted direct Foghorn RPC is
the public edge-bootstrap `PreRegisterEdge` rendezvous after Quartermaster has
validated the bootstrap token and returned a public Foghorn address. Tenant and
media control flows stay on Commodore, which resolves the correct internal
Foghorn through Quartermaster routing.

## Kafka Authentication

The mesh is not a Kafka credential. Every Kafka listener authenticates its
peer, and the brokers authorize every client principal:

| Listener                       | Port                | Mechanism                                            | Principal                                         |
| ------------------------------ | ------------------- | ---------------------------------------------------- | ------------------------------------------------- |
| Broker (`SASL`)                | broker port + 2     | SASL_PLAINTEXT, SCRAM-SHA-512                        | each service, `kafka-broker`, `kafka-mirrormaker` |
| Controller (`CONTROLLER_SASL`) | controller port + 2 | SASL_PLAINTEXT, PLAIN (KRaft cannot use SCRAM there) | `kafka-controller`, `kafka-broker`                |

`StandardAuthorizer` runs on every node with `allow.everyone.if.no.acl.found=false`.
`kafka-broker` and `kafka-controller` are super users. Each service principal is
its deploy name and gets only the topics it produces to, the topics and groups
it consumes, and the session-revocation broadcast topics it reads, including the
`<source>.`-prefixed copies MirrorMaker2 writes (`kafkaServiceGrants` in
`cli/cmd/kafka_auth.go`). `kafka-mirrormaker` reads every topic and owns only
its internal `mm2-` topics, `heartbeats` and the source-prefixed copies.

Every password derives from `KAFKA_SCRAM_ROOT_SECRET` with HKDF-SHA256 and the
principal name (`cli/pkg/credentials/kafka.go`). The root never reaches a
service env (`removeInfraOnlyEnv`); each service gets its own
`KAFKA_SASL_USERNAME`/`KAFKA_SASL_PASSWORD` and `KAFKA_BROKERS` on the SASL
port. Brokers converge the SCRAM credentials and ACLs with
`kafka-auth-sync.py`, which also removes stale bindings of the principals it
manages. Local admin tools (topic init, validation, the CLI's health and
diagnostics) read their address and client config from
`/opt/kafka/config/frameworks-kafka-admin.bootstrap`.

A cluster that ran without authentication moves through four stages, each a
rolling pass the CLI reads back from the `# frameworks-kafka-auth-stage=` line
of every node's properties:

| Stage      | Listeners served                             | Peers dial | Authorizer                   |
| ---------- | -------------------------------------------- | ---------- | ---------------------------- |
| `open`     | PLAINTEXT, CONTROLLER                        | PLAINTEXT  | off                          |
| `listen`   | PLAINTEXT, SASL, CONTROLLER, CONTROLLER_SASL | PLAINTEXT  | off                          |
| `switch`   | PLAINTEXT, SASL, CONTROLLER, CONTROLLER_SASL | SASL       | on, `ANONYMOUS` a super user |
| `enforced` | SASL, CONTROLLER_SASL                        | SASL       | on                           |

`release apply` rolls an `open` cluster to `listen` and then to `switch` in host
convergence, renders the services with SASL in the service upgrades, and closes
PLAINTEXT (`enforced`) afterwards only once no Kafka client process on any host
runs without `KAFKA_SASL_USERNAME` and every MirrorMaker2 cluster block uses
SASL; otherwise it names the clients and the next run retries. `cluster
provision` moves a cluster one stage per run. A new cluster formats enforced,
with the `kafka-broker` SCRAM credential written at format time.

## Service Token

`SERVICE_TOKEN` is one bearer shared by every platform service, Privateer on
every mesh host, the network observer, the Livepeer gateway and the CLI. Every
receiver checks it through `pkg/auth.ServiceTokens` (gRPC interceptors,
internal HTTP endpoints, and the debug surface). A receiver's typed config
also loads `SERVICE_TOKEN_ACCEPTED` during rotation. Senders use
`SERVICE_TOKEN` for outgoing calls, and provisioning supplies the additional
token only to processes that verify it.

`frameworks cluster secrets rotate-service-token --stage <begin|promote|finish>`
computes each step from the shared env; every step is one shared-env change
followed by one rollout of every service. Native services restart when either
token changes, including services that normally reload other env settings.

| Stage   | Shared env after the step                         | During the rollout                                                 |
| ------- | ------------------------------------------------- | ------------------------------------------------------------------ |
| begin   | `SERVICE_TOKEN=old`, `SERVICE_TOKEN_ACCEPTED=new` | all replicas send old; rolled ones also accept new                 |
| promote | `SERVICE_TOKEN=new`, `SERVICE_TOKEN_ACCEPTED=old` | rolled replicas send new, which un-rolled ones accept since begin  |
| finish  | `SERVICE_TOKEN=new`                               | every replica already sends new, so dropping old rejects no caller |

The token is not scoped per service: a receiver cannot tell which service
called, and any host that holds it can call any internal API as a service.
Per-service tokens derived from one root would need every receiver to hold
that root, which restores the shared secret, so scoping needs either one
verifier entry per caller or the internal CA's client certificates (see Open
Items). The CLI keeps the token off processes that never read it (Chartroom,
Foredeck, Logbook, Metabase, Grafana, the Livepeer signer, Chatwoot and
Listmonk); Privateer still holds it on every mesh host, auxiliary ones
included, because it authenticates its mesh and certificate calls with it.

## Environment Knobs

| Variable                                                      | Scope                                                                                   |
| ------------------------------------------------------------- | --------------------------------------------------------------------------------------- |
| `GRPC_TLS_CERT_PATH`, `GRPC_TLS_KEY_PATH`, `GRPC_TLS_CA_PATH` | Internal gRPC TLS files                                                                 |
| `GRPC_ALLOW_INSECURE`                                         | Internal gRPC dev/test escape hatch only                                                |
| `BIND_ADDRS`                                                  | Addresses a Go service's listeners bind (empty: every one)                              |
| `<SERVICE>_GRPC_TLS_SERVER_NAME`                              | Per-client override at service entrypoints                                              |
| `FOGHORN_INTERNAL_GRPC_BIND_ADDR`                             | Foghorn internal listener, default `:18019`                                             |
| `FOGHORN_EXTERNAL_GRPC_BIND_ADDR`                             | Foghorn external listener, default `:18029`; its port is the one edge bootstrap returns |
| `FOGHORN_RELAY_ADVERTISE_ADDR`                                | Internal HA relay address stored in Redis connection ownership                          |
| `FRAMEWORKS_BOOTSTRAP_INSECURE`                               | Privateer HTTPS bootstrap dev/test escape hatch only                                    |

## Open Items

- Intermediate CA rotation is tracked in `docs/rfcs/internal-ca-intermediate-rotation.md`.
- Internal leaves carry a SPIFFE-style node/service identity, verified only on
  Foghorn PeerChannel. Every other internal RPC still authenticates by the shared
  service token; see `docs/rfcs/service-identity-and-cluster-binding.md`.

## Restart-safe edge configuration

Foghorn persists the last complete Helmsman `ConfigSeed`, including tenant/site
configuration and the complete TLS bundle set. A restart with Quartermaster or
Navigator unavailable preserves only fields whose authority could not be
resolved; an authoritative empty response removes stale state, and a partial
TLS refresh cannot replace a complete last-good set. Helmsman persists and
reapplies its last-good configuration locally, so an already provisioned media
node does not require a control-plane read merely to restart. Certificate hard
expiry remains the honest availability boundary; persistence never extends a
certificate's validity.

The Ed25519 media-authority trust set and X25519 cell seal keys are separate
from both TLS systems above. Their production render/custody rules are described
in [Media-cluster authority](media-authority.md).

## Tenant aliases on edges and hosted playback

A tenant alias is a logical service identity across its authorized clusters.
Navigator issues the alias apex and `*.{tenant}.cdn.{root}` together. The same
bundle covers the tenant's ingress, egress and Foghorn labels; adding a replica
does not require another tenant hostname or certificate.

Edges receive the complete bundle set through ConfigSeed. Helmsman installs it
in Caddy and acknowledges the applied revision. Hosted playback uses a separate
TLS termination path: public HTTPS ends at Nginx, which proxies plain HTTP to
Foghorn's public playback router. Foghorn's external gRPC certificate holder is
not that HTTPS terminator.

Privateer obtains the local running Foghorn instances from Quartermaster and
resolves each instance's served-cluster assignments. It lists alias-eligible
tenants for the union of those media scopes. Its own physical mesh cluster ID
is not a substitute for those scopes. A failed or incomplete discovery response
preserves the existing inventory. Tenant eligibility is checked on each sync;
only renewal reads for unchanged, valid certificates use the certificate refresh
interval. New tenants and withdrawals do not wait for that interval.

Privateer validates certificate/key agreement, validity and the authoritative
alias apex/wildcard SAN pair before publishing material. During a pending rename,
Navigator's last-good SANs remain the serving identity. Certificate generations
are immutable under:

`/etc/frameworks/ingress/tls/tenant-alias/revisions/{alias}/{digest}/tls.{crt,key}`

The Privateer-owned `tenant-alias/nginx.map` maps SNI hostnames to these
generations. A single generic Nginx server includes that inventory. Privateer
writes the complete map atomically and requests the normal ingress reload.
Native and Docker root configurations set `map_hash_bucket_size 512` so a full
253-character DNS hostname fits with Nginx's hash metadata. The separate
`server_names_hash_bucket_size` setting does not size the SNI inventory map.
The root-owned reload helper pins the inventory with a shared directory lock,
validates and reloads the native service or Docker container, and records the
accepted map digest in `/run/frameworks-nginx/tenant-alias.applied`. Privateer
uses a nonblocking exclusive publication lock and reports an unapplied inventory
as a degraded `public_ingress` health check, independently of mesh liveness.
Existing workers retain their loaded generation, and new workers select the
new pair. No tenant-specific server blocks or operator edits are required.
Old generations remain until certificate expiry so a retiring worker cannot
lose its pair; sync removes expired unused generations. The durable
`manifest.json` records the current tenant-to-generation view without storing
private-key content. A restart compares the root-owned apply receipt with the
current map and requests application if they differ. Merely writing files or
touching the trigger never advances the applied state.

The dedicated `frameworks-ingress` group gives the Nginx worker access to public
certificate directories and keys. It does not grant access to Privateer's mesh
credentials or the internal-PKI `frameworks` group. Keys remain mode `0640`;
directories are setgid and group-traversable. Native provisioning and the Docker
proxy reader setup preserve the same ownership boundary.

`cert_issued` proves issuance, and the alias `dns_ready` flag proves an edge
ACK-gated DNS member. Hosted Foghorn membership has a separate check: before
publishing an address, Navigator connects directly to that public IP with the
alias as SNI, verifies system trust and hostname, and compares the served leaf
with the current tenant bundle. A new member that has not applied the bundle is
withheld from playback DNS. Existing members remain published while serving a
trusted, unexpired certificate for that alias during renewal. An inconclusive
connection failure preserves an existing member; a verified certificate failure
removes it. This probe runs in asynchronous DNS reconciliation,
not admission or playback resolution. Rollout verification also exercises HLS
through each published playback address. The automatic reconciliation
and proxy convergence must both be deployed; a Go gRPC listener change cannot
repair TLS terminated upstream by Nginx.

## Replacing and revoking public certificates

`frameworks admin certificates` lists, replaces and revokes the certificates in
`navigator.tls_bundles` and `navigator.certificates`. Navigator accepts these
calls only with a service credential or a platform-operator session, and never
returns key material.

- **Replace.** `ReplaceCertificate` names the public key to get rid of. Navigator
  uses the normal issuance path (domain checks, issuance lease, the issuing CA
  first) but does not count a stored certificate on that key as fresh. lego
  generates a key for every order, and Navigator refuses to store a certificate
  that comes back on the replaced key. A subject that is already on another key
  is left alone, so a repeated request orders nothing. When the CA refuses the
  order or Navigator stops before storing it, the current certificate stays.
- **Keep the old one.** The statement that stores or deletes a certificate also
  copies the previous one, with its encrypted key, to
  `navigator.superseded_certificates`. This includes ordinary renewals. The hourly
  renewal worker deletes rows whose certificate has expired.
- **Distribute.** Consumers read a replacement as they read a renewal: Foghorn's
  external listener within 30 seconds, edges through the hourly ConfigSeed or
  their next reconnect, ingress hosts at the next Privateer certificate sync.
  Certificate files on an edge keep their path, so Helmsman makes Caddy load
  them again whenever their content changed. A certificate that
  `frameworks edge provision --fetch-cert` placed on a host is not distributed;
  provision that host again.
- **Check.** `GetCertificateServing` opens a TLS connection from Navigator to
  every edge, the healthy Foghorn hosts of the subject's clusters and its ingress
  hosts, and compares the public key each one presents. Nodes that are retired
  or evicted are not checked.
- **Revoke.** Navigator signs the revocation with the old certificate's own key,
  gives the reason `keyCompromise`, then deletes that key. It refuses while an
  endpoint serves the old key, or an expected endpoint does not serve the new
  one, unless the operator forces it. A current certificate is always refused.

`platform:pool-multi` has no endpoint this check knows, so revoking it needs
`--force`.

A node identity decides who receives certificates over ConfigSeed. When a node's
keys may be exposed, rotate its identity before replacing the certificates it
received; see [node enrollment](node-enrollment.md#node-whose-keys-may-be-exposed).

## Private-edge bootstrap and persistent control identity

Quartermaster returns two public endpoint roles for a cluster-bound edge token.
`bootstrap_foghorn_grpc_addr` is the assigned control cell's existing Foghorn DNS
pool, used by Bridge's narrow `PreRegisterEdge` rendezvous. `foghorn_grpc_addr`
remains the private cluster's persistent control hostname. Both use verified TLS;
public bootstrap uses system trust and the requested hostname. Token validation
and preregistration remain non-consuming. Enrollment consumes the token when
Quartermaster creates the node.

A tenant creates a private cluster at no cost, so creation records ownership,
access and Foghorn assignments but no certificate intent. Quartermaster records
the wildcard certificate intent when a machine first presents a valid `edge_node`
token for the cluster. It cannot wait for the node row: the machine enrolls
through `foghorn.<cluster>`, whose name this certificate covers. Navigator's
wildcard pass skips a tenant-owned cluster that has neither an intent nor a node.
Preregistration reports
`BOOTSTRAP_PUBLIC_IDENTITY_PENDING` until the answering replica has a valid
certificate for the persistent private hostname. Navigator reconciles desired
certificate intent; Foghorn coalesces certificate refresh hints and repairs its
public SNI set every 30 seconds. Full edge ConfigSeed certificate refresh retains
its separate interval. The public holder contains Navigator certificates only,
rejects unknown or missing SNI, and rejects expired leaves at selection time.
Internal listeners retain their independent file-based mesh certificate.

Bootstrap's client resolves the cell pool and uses round-robin verified
subchannels. Its advisory retries preserve the token and preferred node identity,
with per-attempt and operation cancellation. A private-identity pending member
does not prevent a ready replica from answering within that operation. Caller
cancellation wins over the last observed pending state. Those retries have their own policy
and do not open the circuit breaker used by durable media-control calls.

The address returned for Helmsman's persistent connection stays private-cluster
scoped. On control-cell reassignment, Quartermaster's assignments and private DNS
move to the new cell; the old Foghorn releases the control stream, and Helmsman
re-resolves that private name, tries the returned addresses and retains its
hostname as SNI. Persisting the old cell's bootstrap pool on the edge would
prevent this move.

## ConfigSeed acceptance and DNS publication

Navigator acknowledges a ConfigSeed apply result after validating and persisting
its authority, revision and delivery fences. External DNS publication runs from
the service-owned alias worker, with four workers and one in-flight job per
tenant. RPC wake hints are coalesced and nonblocking. Periodic reconciliation
reads durable state and waits for bounded queue capacity, so inventory beyond
the 256-entry hint buffer is still visited. Provider failures and caller
cancellation do not undo an accepted ACK; service cancellation stops queued
repair work. Existing alias revision/CAS checks remain authoritative at publish.

Hosted playback DNS distinguishes new members from addresses already published for that alias. A new member requires the current trusted certificate. An existing member stays eligible while serving a valid prior certificate during rotation, or when a transport failure prevents observing its certificate. A completed handshake that proves the certificate invalid for the alias removes that member. Existing service-health eligibility still applies.
