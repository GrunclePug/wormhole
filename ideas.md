# Magic Wormhole (Pure-Go) Usage Ideas & Workflows

A collection of practical workflows, pipe recipes, and usage patterns for `wormhole`.

---

## Table of Contents
1. [Interactive Encrypted Chat](#1-interactive-encrypted-chat)
2. [One-Way Encrypted Stream & Listener](#2-one-way-encrypted-stream--listener-wormhole-listen---silent)
3. [Piped UNIX Streaming (`send -` & `receive -`)](#3-piped-unix-streaming)
4. [Interactive Multi-line Notes & Pastes](#4-interactive-multi-line-notes)
5. [One-Shot Text Messages](#5-one-shot-text-messages)
6. [File and Directory Transfers](#6-file-and-directory-transfers)
7. [Git Repository & Bundle Transfer](#7-git-repository--bundle-transfer)
8. [Database Backup & Migration Streaming](#8-database-backup--migration-streaming)
9. [Predefined Custom Codes & Service Automation](#9-predefined-custom-codes--service-automation)
10. [Encrypted TCP Port Forwarding (`wormhole tunnel`)](#10-encrypted-tcp-port-forwarding-wormhole-tunnel)
11. [Cross-Platform System Clipboard Sharing (`wormhole clip`)](#11-cross-platform-system-clipboard-sharing-wormhole-clip)
12. [Instant SSH Across NAT & Firewalls (`wormhole ssh`)](#12-instant-ssh-across-nat--firewalls-wormhole-ssh)
13. [Embedded Relay & Transit Helper Server (`wormhole relay`)](#13-embedded-relay--transit-helper-server-wormhole-relay)
14. [Interrupted Transfer Resuming (`--resume`)](#14-interrupted-transfer-resuming---resume)
15. [Terminal QR Codes for Mobile Sync (`--qr`)](#15-terminal-qr-codes-for-mobile-sync---qr)
16. [Interactive TUI Menu Wizard (`wormhole menu`)](#16-interactive-tui-menu-wizard-wormhole-menu)
17. [Future Feature Exploration](#17-future-feature-exploration)

---

## 1. Interactive Encrypted Chat
Start an end-to-end encrypted terminal chat session between two computers without accounts, servers, or configuration.

```bash
# Terminal 1 (Host):
wormhole chat
# Output: Wormhole code is: 4-company-rematch

# Terminal 2 (Peer):
wormhole chat 4-company-rematch
```

**Commands inside chat:**
- Type any message and press `Enter` to send.
- Type `/quit` or `/exit` to leave.

---

## 2. One-Way Encrypted Stream & Listener (`wormhole listen` / `--silent`)
Turn Wormhole into a secure real-time message consumer / stream. The listener only receives incoming messages and streams raw text directly to `stdout`.

```bash
# Receiver / Listener (Machine B):
wormhole listen --silent 7-foo-bar > live_events.jsonl

# Sender (Machine A):
wormhole chat 7-foo-bar
```
Or stream command lines continuously from sender to receiver:
```bash
# Sender streams events:
tail -f access.log | wormhole chat --silent 7-foo-bar

# Receiver processes stream with jq or grep:
wormhole listen --silent 7-foo-bar | grep --line-buffered "ERROR"
```

---

## 3. Piped UNIX Streaming (`send -` & `receive -`)
Stream standard input on one machine directly into standard output on another machine through an encrypted transit tunnel.

### Direct Text / Pipe
```bash
# Sender:
echo "Hello from my terminal pipeline!" | wormhole send -

# Receiver:
wormhole receive - <code > received.txt
```

### Tar Archive Streaming (Fast Directory Sync)
Stream an uncompressed or compressed archive directly over the wire without writing temporary archive files to disk:
```bash
# Sender:
tar -czf - ./project | wormhole send -

# Receiver:
wormhole receive - <code> | tar -xzf -
```

---

## 3. Interactive Multi-line Notes
Draft multi-line notes or paste clipboard content directly into the terminal, finishing with `Ctrl+D` (EOF):

```bash
# Sender:
wormhole send -
# Type or paste your multi-line content:
# > Meeting notes:
# > 1. Architecture review
# > 2. Protocol specifications
# Press Ctrl+D when finished.

# Receiver:
wormhole receive - <code> > meeting_notes.md
```

---

## 4. One-Shot Text Messages
Send a quick one-line token, secret, or password directly:

```bash
# Sender:
wormhole send --text "DATABASE_SECRET_KEY=supersecretpassword123"

# Receiver:
wormhole receive 9-puppy-carnival
# Output: DATABASE_SECRET_KEY=supersecretpassword123
```

---

## 5. File and Directory Transfers
Securely transfer files and directories with SHA-256 integrity verification and automatic Zip directory packaging:

```bash
# Send single file:
wormhole send photo.png

# Send directory (recursively zipped on the fly):
wormhole send ./my-codebase/

# Receiver (accept with specific output name):
wormhole receive -y -o ./dest/ 3-starlight-momentum
```

---

## 6. Git Repository & Bundle Transfer
Transfer a complete Git repository (including all commits, branches, and tags) between machines without pushing to a remote forge:

```bash
# Sender:
git bundle create - --all | wormhole send -

# Receiver:
wormhole receive - <code> > repo.bundle
git clone repo.bundle my-repo
```

---

## 7. Database Backup & Migration Streaming
Stream database dumps directly between servers without storing gigabyte-sized dump files on intermediate disks:

```bash
# Sender (PostgreSQL):
pg_dump -Fc mydb | wormhole send -

# Receiver (PostgreSQL):
wormhole receive - <code> | pg_restore -d mydb_copy
```

```bash
# Sender (MySQL / MariaDB):
mysqldump --all-databases | gzip -c | wormhole send -

# Receiver (MySQL / MariaDB):
wormhole receive - <code> | gunzip -c | mysql
```

---

## 8. Live Log & Command Output Streaming
Send terminal output, dmesg, or diagnostic logs directly to a coworker or debugging machine:

```bash
# Sender:
journalctl -u my-service -n 1000 | wormhole send -

# Receiver:
wormhole receive - <code> | less
```

---

## 9. Predefined Custom Codes & Service Automation
For automated services, headless background daemons, or quick transfer scenarios where you don't want to manually copy a generated code between machines:

### Automated Service Pipelines (`--code` / `-c`)
Bind both sender and receiver directly to an agreed-upon code. The code can be any string (e.g. `service-sync`, `123-custom-pass`):

```bash
# Service A (Continuous telemetry / event streamer):
python3 telemetry.py | wormhole chat -c metrics-stream --silent

# Service B (Log ingestion listener):
wormhole listen -c metrics-stream --silent | jq .
```

### Scripted File Transfers in CI/CD
```bash
# Production server waiting for artifact:
wormhole receive -y -o /opt/app/build.tar.gz prod-deploy-2026

# CI runner uploading artifact:
wormhole send -c prod-deploy-2026 ./build.tar.gz
```

### Zero-Mode (`-0` / `--zeromode`)
When you prioritize pure speed over password security (e.g. transferring throwaway data between two terminals on your own desk), use zero-mode:

```bash
# Terminal 1:
wormhole send -0 mynotes.txt

# Terminal 2:
wormhole receive -0
```

### Private / Isolated Wormhole Namespaces (`--appid`)
To prevent collisions on the public relay and isolate services from external traffic, scope your wormholes to a private application ID:

```bash
wormhole send --appid mycompany/infra/deploy -c release-v2 app.bin
wormhole receive --appid mycompany/infra/deploy release-v2
```

## 10. Encrypted TCP Port Forwarding (`wormhole tunnel`)
Tunnel any local TCP port through an encrypted, multiplexed Wormhole Transit stream across NATs and firewalls without open router ports or third-party tunneling subscriptions:

```bash
# Machine A (running web service, database, or backend on port 3000):
wormhole tunnel 3000
# Output: Wormhole tunnel code is: 4-bridge-station

# Machine B (remote collaborator / client):
wormhole tunnel --listen 8080 4-bridge-station
# Now curl or visit http://localhost:8080 on Machine B to access Machine A's port 3000!
```

---

## 11. Cross-Platform System Clipboard Sharing (`wormhole clip`)
Copy and paste directly between machines without intermediate files. Works automatically across Wayland (`wl-clipboard`), X11 (`xclip`/`xsel`), macOS (`pbcopy`/`pbpaste`), and Windows:

```bash
# Machine 1 (Copy a token, API key, or snippet):
wormhole clip -0

# Machine 2:
wormhole clip receive -0
# Output: Copied 48 bytes to clipboard!
```

---

## 12. Instant SSH Across NAT & Firewalls (`wormhole ssh`)
SSH into any machine behind a firewall without static IPs, WireGuard, Tailscale, or router port forwards:

```bash
# Server / Host (machine with sshd):
wormhole ssh --serve
# Output: Wormhole tunnel code is: 7-server-remote

# Client:
wormhole ssh user@7-server-remote
# Automatically attaches an interactive SSH session via Wormhole's stdio ProxyCommand!
```

---

## 13. Embedded Relay & Transit Helper Server (`wormhole relay`)
Run your own self-hosted, private, and air-gapped Magic-Wormhole relay server in pure Go with zero external dependencies:

```bash
# Run standalone relay server:
wormhole relay --ws-port 4000 --transit-port 4001

# Point clients to your private relay:
wormhole send --relay-url ws://yourserver.internal:4000/v1 --transit-helper tcp:yourserver.internal:4001 file.tar.gz
```

---

## 14. Interrupted Transfer Resuming (`--resume`)
Resume dropped or interrupted large file transfers without restarting from byte 0:

```bash
# Receiver resumes from partial download:
wormhole receive --resume 9-large-image
# Automatically detects existing file size, offsets sender stream, and verifies SHA-256 integrity upon completion!
```

---

## 15. Terminal QR Codes for Mobile Sync (`--qr`)
Render compact UTF-8 half-block QR codes directly in your terminal for instant pairing with the official Magic Wormhole mobile apps (iOS & Android):

```bash
wormhole send photo.jpg --qr
wormhole chat --qr
```

---

## 16. Interactive TUI Menu Wizard (`wormhole menu`)
Launch a friendly, interactive terminal UI wizard that lets users navigate through all send/receive capabilities, inspect live documentation with `?`, configure transfer parameters, and execute commands:

```bash
wormhole menu
```

### Features:
- **Top-Level Navigation**:
  - `Send` (Files, Directories, Text, System Clipboard, Host TCP Tunnel, Host Ephemeral SSH)
  - `Receive` (Files, System Clipboard, Connect TCP Tunnel, Connect Ephemeral SSH)
  - `Realtime & Two-Way` (Interactive Terminal Chat, One-Way Streaming Listener)
  - `Relay Server` (Self-hosted WebSocket Mailbox & TCP Transit Helper)
- **Live Help Overlay (`?`)**:
  - Press `?` on any hovered item to open a rich documentation modal with descriptions, options, step-by-step usage, and command syntax.
- **Interactive Configuration Wizards**:
  - Prompts for required arguments (file paths, ports, codes) with smart defaults.
  - Generates command previews with an option to execute immediately or copy to clipboard (`[c]`).

---

## 17. Future Feature Exploration
High-impact ideas for future development:
1. **Directory Sync / Watcher Mode (`wormhole sync <dir>`):**
   Watch a folder with `fsnotify` and stream file changes live across an open wormhole channel.
2. **REST API / Daemon Mode (`wormhole daemon`):**
   Expose a lightweight local Unix socket or loopback HTTP server to allow editor plugins (VS Code / Neovim) or desktop scripts to initiate transfers.
3. **Tor / Onion Transport Mode (`--tor`):**
   Route rendezvous and transit sockets through Tor `.onion` addresses for metadata protection and hostile network circumvention.
