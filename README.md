# wormhole

Send files, text and TCP connections from one computer to another with a short code.

## Overview

wormhole is a Go implementation of [Magic Wormhole](https://github.com/magic-wormhole/magic-wormhole). One side gets a code such as `4-purple-sausages`, the other side types it in, and the two computers have an encrypted connection, without accounts or open ports. It exchanges files, directories and text with the original Python client, and adds tunnels, SSH, chat, clipboard sharing and a relay of its own. It ships as a single static binary for Linux.

## Features

* **Files, directories and text**: send them to this program or any other Magic Wormhole client, and receive from them.
* **Pipes**: send standard input and receive to standard output.
* **Resume**: continue an interrupted file transfer, after checking that it is still the same file.
* **TCP tunnels**: give the other side access to one local port, and to nothing else.
* **SSH**: log in to a machine that has no reachable address.
* **Chat**: exchange lines of text, or feed the output of one program into another as it appears.
* **Clipboard**: send the text on one clipboard into another, on Wayland and X11.
* **Menu**: put a command together step by step in a full-screen terminal menu.
* **Own relay**: run the mailbox server and transit relay yourself, for this program and other clients.
* **End-to-end encryption**: the relays never see the code, the contents or their names, and a wrong guess at the code ends the attempt.
* **Single binary**: pure Go, without CGO.

## Installation

### Requirements

* Go 1.27.5 and Make
* `wl-clipboard` on Wayland, or `xclip` or `xsel` on X11, for `clip`
* OpenSSH for `ssh`

### Build

```sh
git clone https://github.com/grunclepug/wormhole.git
cd wormhole
make build
sudo make install    # optional
```

## Usage

On one computer:

```sh
wormhole send photo.jpg
```

It prints a code. On the other computer:

```sh
wormhole receive 4-purple-sausages
```

More examples:

```sh
wormhole send ./project                       # a directory
wormhole send --text "see you at 8"           # a message
pg_dump mydb | wormhole send -                # standard input
wormhole receive - 4-purple-sausages | psql   # standard output
wormhole receive --resume 4-purple-sausages   # continue an interrupted transfer
wormhole clip                                 # the clipboard
wormhole chat                                 # lines of text, both ways
wormhole menu                                 # or choose from a menu
```

`wormhole <command> --help` lists all options of a command. [ideas.md](ideas.md) has more recipes.

### Configuration

There is no configuration file. Options can stand before or after other arguments.

| Variable | Flag | Default | Description |
|----------|------|---------|-------------|
| | `-c`, `--code` | a new code | Use this code: a number, a dash and a password |
| | `--code-length` | `2` | Number of words in a new code |
| | `-0`, `--zeromode` | off | Use the public code `0-`, which protects nothing (not for `tunnel` and `ssh`) |
| | `--verify` | off | Show a verification string and ask whether the other side has the same one (`send`, `receive`, `chat`, `listen`) |
| | `--relay-url` | `wss://relay.magic-wormhole.io/v1` | Mailbox server, the same on both sides |
| | `--transit-helper` | `tcp:transit.magic-wormhole.io:4001` | Transit relay for when there is no direct route (`send`, `receive`, `tunnel`, `ssh`) |
| | `--appid` | depends on the command | Application ID, the same on both sides |
| | `-s`, `--silent` | off | Print only what matters to a script |
| | `-q`, `--hide-progress` | off | Show no progress bar (`send`, `receive`) |
| | `--text` | | Send this text, or with `-`, the text on standard input (`send`) |
| | `--qr` | off | Also show the code as a QR code, for phone apps (`send`) |
| | `-o`, `--output-file` | the sender's name for it | Where to store it: a new name, or a directory (`receive`) |
| | `-y`, `--accept-file` | off | Accept without asking (`receive`) |
| | `-r`, `--resume` | off | Continue an interrupted transfer (`receive`) |
| | `-l`, `--listen` | | Port or address where this side offers the shared port (`tunnel`) |
| | `--listen` | off | Only print what the other side sends (`chat`) |
| | `--stdio` | off | Connect standard input and output to a shared port, once (`tunnel`) |
| | `--serve` | off | Share this machine's SSH server (`ssh`) |
| | `--port` | `22` | Port of that SSH server (`ssh --serve`) |
| | `--host` | `127.0.0.1` | Address to listen on (`relay`) |
| | `--ws-port` | `4000` | Port of the mailbox server (`relay`) |
| | `--transit-port` | `4001` | Port of the transit relay (`relay`) |
| `WORMHOLE_CODE` | | | The code from the other side, for commands that otherwise ask for it. Other users of the machine can see a command line, but not this |
| `TMPDIR` | | `/var/tmp` | Where `send` keeps a packed directory or its standard input until the other side has it |
| `NO_COLOR` | | | Set it to turn off colors in `chat` |

## Receiving Files

`receive` asks before it stores anything, or with `-`, writes it to standard output. The sender only suggests a name: it always ends up in the current directory, or the one given with `-o`, and never replaces a file unless you agree or name that file with `-o` yourself. With `-y`, it doesn't ask, and refuses if the name is taken or belongs to a hidden file.

If a transfer of a file breaks off, what arrived stays in `<name>.wormhole-part`. Send the file again and receive it with `--resume` to continue from there. This needs this program on both sides. Directories and what comes from `send -` have to start over.

## Tunnels and SSH

The side that has the service shares its port:

```sh
wormhole tunnel 3000
```

The other side chooses a port of its own, and finds the service there:

```sh
wormhole tunnel --listen 8080 4-purple-sausages
```

The other side can connect to that one address as often as it likes until one of the two presses Ctrl+C. Both forms use the loopback interface unless you name another address, such as `192.0.2.5:3000` to share a port of another machine, or `--listen 0.0.0.0:8080` to let others use your end.

Other users of the machine that listens can connect to the port too, even on the loopback interface. And to the shared service, every connection seems to come from its own machine, so don't share one that trusts local connections with someone you don't trust.

`wormhole ssh --serve` shares the SSH server, and `wormhole ssh user@4-purple-sausages` logs in through it. The server still asks for a key or password. ssh asks you to confirm the server's host key each time, because these connections have no name to remember it by.

## Running a Relay

Two clients meet at a mailbox server, and use a transit relay if they can't reach each other directly. By default these are the public servers of the Magic Wormhole project. To run both yourself:

```sh
wormhole relay --host 0.0.0.0
```

Then give the clients on both sides its address:

```sh
wormhole send --relay-url ws://relay.example:4000/v1 --transit-helper tcp:relay.example:4001 photo.jpg
```

`chat` and `clip` need only the first option. The relay works with other Magic Wormhole clients too. It keeps everything in memory, has no accounts, and serves everyone who can reach it. Each of its two ports takes 4,096 connections at a time, and 256 from one address or IPv6 /64 network. Only its own machine is exempt, so that a proxy can run there.

## Security

* A code is good for one attempt. Someone who guesses has one chance in 65,536 with the default two words. A wrong guess uses up the code, so you notice it: the right person can't connect any more. Use `--code-length` for longer codes.
* If you choose a code yourself with `--code`, make the part after the number hard to guess, and don't use it twice. Anyone who knows it can take the other side's place.
* `--verify` rules out even a lucky guess: compare the verification strings over another channel.
* The mailbox server learns your address, the number in the code and when you connect. The other side learns your local addresses, to connect directly.

## Development

```sh
make run ARGS="send notes.txt"   # run from source
make test                        # run the tests
make race                        # run the tests with the race detector (needs a C compiler)
make lint                        # go vet and staticcheck
make vuln                        # govulncheck
make build                       # build bin/wormhole
make clean                       # remove build output
```

`make interop` tests transfers in both directions against the Python client and servers, all on this machine. It needs an installation of them:

```sh
python3 -m venv /tmp/wormhole-py
/tmp/wormhole-py/bin/pip install magic-wormhole magic-wormhole-mailbox-server magic-wormhole-transit-relay
make interop WORMHOLE_PY=/tmp/wormhole-py/bin
```

## Contributing

Fork the repository and open a pull request.

## License

MIT. See [LICENSE](LICENSE). The word lists in `internal/rendezvous/wordlist.go` come from Magic Wormhole, copyright (c) 2015 Brian Warner, also under the MIT license.

## Author

Chad Humphries | [Website](https://grunclepug.com/) | [GitHub](https://github.com/GrunclePug) | [More projects](https://github.com/GrunclePug?tab=repositories)
