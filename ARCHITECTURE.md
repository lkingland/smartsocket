# smartsocket architecture

How smartsocket is built: the sockets it owns, how it decides where each
connection goes, and how `pinentry-smart` gets a PIN prompt to the right
screen. The [README](README.md) covers what it does and how to set it up.

## The pieces

| Piece | What it is | Source |
|---|---|---|
| `smartsocket` | The router. A Go program that accepts connections on the two well-known gpg-agent sockets and proxies each one to a remote or a local agent. | `cmd/smartsocket/main.go` |
| `pinentry-smart` | A pinentry that forwards the PIN prompt to the client's native pinentry, or falls back to a local one. | `cmd/pinentry-smart/main.go` |
| `smartsocket-gpg.socket`, `smartsocket-ssh.socket` | systemd user sockets that own the well-known paths and activate `smartsocket.service`. | repo root |
| `gpg-agent-local.socket`, `gpg-agent-ssh-local.socket`, `gpg-agent-local.service` | A dedicated, socket-activated local gpg-agent behind `.local` paths. | repo root |
| `Makefile` | Builds both programs, installs them to `~/.local/bin`, installs the units to `~/.local/share/systemd/user`, and masks the stock gpg-agent units. | repo root |

## Socket layout

Every path lives in `/run/user/1000/gnupg`.

| Role | GPG / Assuan | SSH agent |
|---|---|---|
| Well-known, owned by smartsocket | `S.gpg-agent` | `S.gpg-agent.ssh` |
| Remote, forwarded from the client by `RemoteForward` | `S.gpg-agent.remote` | `S.gpg-agent.ssh.remote` |
| Local, owned by `gpg-agent-local` | `S.gpg-agent.local` | `S.gpg-agent.ssh.local` |
| Standalone mode only | `S.gpg-agent.smart` | `S.gpg-agent.ssh.smart` |
| PIN prompt, reverse-forwarded from the client | `S.pinentry` | |

```mermaid
flowchart LR
    subgraph laptop["💻 Client / laptop"]
        ykc["🔑 YubiKey"] --- agc["gpg-agent<br/>+ ssh support"]
    end

    subgraph host["🗄️ Server — smartsocket host"]
        tools["Client tools<br/>ssh · git · gpg"]

        subgraph wk["Well-known sockets (what clients use)"]
            wkgpg["S.gpg-agent"]
            wkssh["S.gpg-agent.ssh"]
        end

        smart(("smartsocket<br/>key-aware router"))

        subgraph rem["Remote — forwarded over SSH"]
            rgpg["S.gpg-agent.remote"]
            rssh["S.gpg-agent.ssh.remote"]
        end

        subgraph loc["Local gpg-agent (socket-activated)"]
            lgpg["S.gpg-agent.local"]
            lssh["S.gpg-agent.ssh.local"]
            agl["gpg-agent-local"]
            lgpg --> agl
            lssh --> agl
        end

        yks["🔑 local YubiKey<br/>(optional)"]

        tools --> wk
        wk -->|"systemd<br/>socket activation"| smart
        smart -->|"remote holds a key"| rem
        smart -->|"otherwise"| loc
        agl --> yks
    end

    agc ==>|"SSH RemoteForward"| rem

    classDef router fill:#cfe8ff,stroke:#0969da,stroke-width:2px,color:#082b52;
    classDef sock fill:#efe6ff,stroke:#8250df,color:#2a1152;
    classDef key fill:#fff3bf,stroke:#bf8700,color:#3d2f00;
    classDef agent fill:#d7f5dd,stroke:#1a7f37,color:#08260f;
    class smart router;
    class wkgpg,wkssh,rgpg,rssh,lgpg,lssh sock;
    class ykc,yks key;
    class agc,agl agent;
```

## Socket activation

systemd owns the well-known paths, so they exist before smartsocket runs and
survive its restarts. Each socket unit names its descriptor
(`FileDescriptorName=gpg` and `=ssh`) and points at `smartsocket.service`.

On start, `getSystemdListeners` checks that `LISTEN_PID` is its own pid, reads
`LISTEN_FDS` and `LISTEN_FDNAMES`, wraps each descriptor from 3 upward as a
listener, and keys it by name. It then unsets the three variables so no child
inherits them. Each named listener gets its own accept loop, and every
accepted connection is handed to `proxy` in its own goroutine.

The local agent is built the same way. `gpg-agent-local.service` runs
`gpg-agent --supervised`, which takes its listeners from systemd: the
descriptor named `std` becomes the Assuan socket and the one named `ssh` the
ssh-agent socket. `make enable` masks the stock `gpg-agent.socket`,
`gpg-agent-ssh.socket` and `gpg-agent.service`, so nothing else binds the
well-known paths.

**Standalone mode.** Without socket activation, smartsocket listens on the
`.smart` paths itself and removes them on shutdown. It is meant for testing
and for systems without systemd; clients have to be pointed at those paths.

## The routing decision

Routing happens per connection: a new connection probes the remote again, so
a key that arrives or leaves takes effect on the next request with no state to
go stale.

```mermaid
flowchart TD
    start(["New connection on<br/>S.gpg-agent · S.gpg-agent.ssh"]) --> probe{"Probe the .remote socket —<br/>backed by a usable key?"}
    probe -->|"ssh: ≥1 identity offered<br/>gpg: SCD SERIALNO returns a card serial"| remote["Route to REMOTE<br/>forwarded YubiKey"]
    probe -->|"unreachable · empty · malformed · timeout"| local["Route to LOCAL<br/>local gpg-agent"]

    classDef active fill:#d7f5dd,stroke:#1a7f37,stroke-width:2px,color:#08260f;
    classDef fallback fill:#ffe1c2,stroke:#bc4c00,stroke-width:2px,color:#5a2600;
    classDef q fill:#cfe8ff,stroke:#0969da,color:#082b52;
    class remote active;
    class local fallback;
    class probe q;
```

`remoteUsable` picks the probe by socket type. Both probes dial with a 500 ms
timeout and give the whole exchange a 1 s deadline. Both are `var`s so the
tests can shrink them.

**SSH probe** (`sshHasIdentities`). It speaks the ssh-agent protocol directly:
- Sends `SSH_AGENTC_REQUEST_IDENTITIES`, which is a 4-byte length of 1 followed by type 11.
- Reads the 4-byte reply length and refuses anything under 5 bytes or over 256 KiB.
- Requires reply type 12 (`SSH_AGENT_IDENTITIES_ANSWER`) and an identity count of at least one.

**GPG probe** (`gpgCardPresent`). It speaks Assuan:
- Reads the agent's greeting and requires `OK`.
- Sends `SCD SERIALNO`.
- Reads lines until one decides it. `S SERIALNO` means a card is reachable. `ERR`, or an `OK` with no serial before it, means no usable card. Other status lines are skipped.

A card serial is the right signal because the signing key lives on the card:
an agent that can reach a card can sign.

**The invariant: fail toward local.** Any doubt routes local: an unreachable
socket, an empty agent, a malformed reply, a timeout, or a socket type with no
probe of its own. A new socket type has to add its own probe rather than fall
back to "connectable means usable". This is what fixes the empty-forward
hijack: pull the key from the laptop while the SSH session lingers, and the
forwarded agent is still connectable but holds nothing, so the router goes
local.

**The proxy.** Once the target is chosen, `proxy` dials it and copies bytes
both ways with two goroutines. The connection ends when either direction
finishes. A target that cannot be dialed is logged and the client connection
is closed.

## pinentry-smart

gpg-agent execs its `pinentry-program` and speaks the Assuan pinentry
protocol over stdin and stdout. In that protocol the pinentry speaks first,
with an `OK` greeting. `pinentry-smart` uses that ordering to decide safely:

```mermaid
sequenceDiagram
    autonumber
    participant A as gpg-agent-local
    participant P as pinentry-smart
    participant C as client pinentry (laptop)

    Note over A,P: on the server — local YubiKey serves, card PIN needed
    A->>P: exec, then speak Assuan over stdin/stdout
    P->>P: is S.pinentry a live pinentry socket?
    alt client connected — socket live, sends Assuan "OK"
        P->>C: relay dialogue over reverse-forwarded S.pinentry
        C->>C: native dialog drawn in laptop GUI, user types PIN
        C-->>A: PIN (relayed back through pinentry-smart)
        Note over A: unlock local YubiKey ✅
    else no client / stale socket
        P-->>A: syscall.Exec local fallback (pinentry-curses)
        Note over A: PIN read on server console ✅
    end
```

1. **Is a client there?** `S.pinentry` exists only while the client's SSH session is up: the client `RemoteForward`s it, and sshd's `StreamLocalBindUnlink yes` clears it on teardown. The path must be a socket.
2. **Is a pinentry behind it?** Dial with a 2 s timeout, then wait up to 3 s for a line starting with `OK`. A socket left over from a dead responder gives EOF or garbage here.
3. **Commit.** Only after the greeting does it read anything from gpg-agent. It replays the greeting it consumed to gpg-agent, clears the deadline, and relays both directions until the dialogue ends.
   The relay ends when either side does, not when both have. If the client leaves with the prompt still open, gpg-agent is waiting for an answer and will never write again, so a relay that waited for both sides would hold the card for as long as gpg-agent lives, and every later card request would queue behind it. So:
   - The far end closing after gpg-agent's `BYE` is the dialogue finishing, and the relay ends cleanly.
   - The far end closing at any other point is an abandoned prompt. `pinentry-smart` exits 1: its closed stdout fails gpg-agent's pending read, so the card is free again, and the status marks it in the logs.
   - gpg-agent hanging up first gives the far end up to 5 s to finish, then the relay ends anyway.

   This ends a prompt whose client has gone. A prompt still showing on a client he has walked away from is gpg-agent's `pinentry-timeout` to bound.
4. **Otherwise, fall back.** Because nothing was read from stdin yet, the local pinentry gets a clean dialogue. `fallback` uses `syscall.Exec` to replace the process rather than fork a child. The local pinentry then keeps gpg-agent's pid, descriptors, process group and controlling tty. A forked child lands in another process group, cannot take the tty's foreground to read the PIN, and the agent reports "agent refused operation".

The socket path defaults to `/run/user/<uid>/gnupg/S.pinentry` and the
fallback to `/usr/bin/pinentry-curses`. `PINENTRY_SMART_SOCKET` and
`PINENTRY_SMART_FALLBACK` override them. gpg-agent runs `pinentry-program`
with no PATH search, so its configured path must be absolute.

## The rogue-agent failure

Any process that runs `gpg-agent --use-standard-socket --daemon` will
`unlink()` the file at `/run/user/<uid>/gnupg/S.gpg-agent{,.ssh}` and bind its
own listener there. That
includes `gpgconf --launch gpg-agent`, and `gpg-connect-agent` without
`--no-autostart`. systemd's listener survives in the kernel, but the path now
leads to the rogue agent, which bypasses smartsocket.

The discriminator is the listener count on the path: `ss -lxn | grep
S.gpg-agent`. Two listeners mean a steal (smartsocket's has a backlog of 4096,
the rogue's 64). One listener means the router is working and chose local on
purpose. The README's Known issues section has the recovery and prevention
steps.

## Tests

| Test | What it pins |
|---|---|
| `TestSshHasIdentities` | The ssh-agent probe: two keys, one key, an empty forward, an unreachable socket, a short reply, and the wrong answer type. |
| `TestGpgCardPresent` | The Assuan probe: card present, key pulled, a bad greeting, a bare `OK` with no serial, a serial after a status line, and an unreachable socket. |
| `TestRemoteUsableDispatch` | Each socket type gets its own probe, and an unknown type routes local. |
| `TestProbeFailsClosedOnTimeout` | A remote that never answers routes local. |
| `TestForwardLiveRemote` | `pinentry-smart` relays a full dialogue to a live pinentry, and half-closes the socket when gpg-agent's side ends. |
| `TestForwardDeadResponder` | A socket with no responder behind it falls back, and leaves gpg-agent's input unread for the fallback. |
| `TestForwardNonOKGreeting` | A greeting other than `OK` falls back. |
| `TestForwardNoSocket` | No socket at all falls back. |
| `TestForwardEndsWhenTheFarEndLeaves` | A client that leaves mid-prompt ends the relay even though gpg-agent is still waiting, as abandoned. |
| `TestForwardAnsweredDialogueEndsClean` | The far end closing after `BYE` is a finished dialogue, and its reply is relayed. |
| `TestForwardGpgAgentLeavingIsBounded` | gpg-agent hanging up gives a silent far end only a short grace. |
| `TestAnAbandonedPromptExitsNonZero` | The binary itself exits, with status 1, when its client leaves. |

Run them with `go test ./...`.

## Known limits

- **uid 1000.** `smartsocket` hardcodes `/run/user/1000/gnupg` as its socket directory, and the README's examples assume it. `pinentry-smart` already derives the path from the real uid. The router does not yet.
- **One probe per connection.** Each connection pays for a probe, normally well under the 1 s deadline. A slow forward that exceeds it routes local for that connection.
- **Half-close.** The router ends a connection when either direction finishes copying, which suits the request and response protocols it carries.
