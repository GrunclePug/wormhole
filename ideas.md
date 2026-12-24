# Usage Ideas

Recipes for `wormhole`. In the examples, `4-purple-sausages` stands for the code that the first side shows. The [README](README.md) explains the commands, and `wormhole <command> --help` lists their options.

## Files and directories

```sh
wormhole send photo.png
wormhole send ./my-codebase                         # packed as a zip file on the way
wormhole receive -o ./dest/ 4-purple-sausages       # into an existing directory
wormhole receive -y -o new.png 4-purple-sausages    # without asking, under this name
```

If it breaks off, send it again and continue where it stopped:

```sh
wormhole receive --resume 4-purple-sausages
```

`receive` finds what is left of the last attempt in `photo.png.wormhole-part`. The two sides first check that this is the start of the same file, and otherwise start over.

## Text messages

```sh
wormhole send --text "the door code is 1234"
```

Other users of the machine can see a command line while the command runs. For real secrets, use the clipboard, or have it ask for the message:

```sh
wormhole send --text -
```

## Pipes

`send -` reads its whole input before it sends anything, because the protocol needs to know the size. It keeps it in a temporary file, so `$TMPDIR`, or `/var/tmp` if that isn't set, needs enough room.

```sh
# a directory, with owners and links intact
tar -czf - ./project | wormhole send -
wormhole receive - 4-purple-sausages | tar -xzf -

# a git repository with its history, without a server
git bundle create - --all | wormhole send -
wormhole receive - 4-purple-sausages > repo.bundle && git clone repo.bundle

# a database
pg_dump -Fc mydb | wormhole send -
wormhole receive - 4-purple-sausages | pg_restore -d mydb_copy

# logs
journalctl -u my-service -n 1000 | wormhole send -
wormhole receive -y - 4-purple-sausages | less    # less needs the terminal, so no question
```

With several lines to type or paste, run `wormhole send -` and finish with Ctrl+D.

## Chat and live streams

```sh
wormhole chat                       # shows a code
wormhole chat 4-purple-sausages     # on the other side
```

`/quit` or Ctrl+C leaves. With `--silent`, `chat` and `listen` make a pipe that passes on every line as it appears:

```sh
wormhole listen --silent | grep --line-buffered ERROR         # shows a code on standard error
tail -f access.log | wormhole chat --silent 4-purple-sausages
```

Every line goes through the mailbox server, so this is for messages and logs rather than for bulk data.

## Clipboard

```sh
wormhole clip
wormhole clip receive 4-purple-sausages
```

## Tunnels

```sh
wormhole tunnel 3000                                 # shares 127.0.0.1:3000
wormhole tunnel --listen 8080 4-purple-sausages      # makes it 127.0.0.1:8080 over there
```

This works for anything on one TCP port: a web server under development, a database, a VNC session, or an SSH server, which has a command of its own:

```sh
wormhole ssh --serve
wormhole ssh user@4-purple-sausages
```

## Codes of your own

Both sides can agree on a code in advance. It must start with a number and a dash, which is the part that the mailbox server sees:

```sh
wormhole receive -y -o build.tar.gz --code "$DEPLOY_CODE"    # waits for the sender
wormhole send --code "$DEPLOY_CODE" ./build.tar.gz
```

Make the rest long and random, since a waiting receiver gives an attacker one guess each time. Something like this will do:

```sh
echo "$((RANDOM + 1000))-$(openssl rand -hex 16)"
```

`-0` is short for the code `0-`. Anyone on the same relay can take part, so it is only for a relay that nobody else can reach.

## A relay of your own

```sh
wormhole relay --host 0.0.0.0
wormhole send --relay-url ws://relay.example:4000/v1 --transit-helper tcp:relay.example:4001 file.tar.gz
```

This also works on a network without internet access.

## Phones

```sh
wormhole send --qr photo.jpg
```

Apps that speak the Magic Wormhole protocol can scan the code. They can exchange files, but don't know about chat, tunnels or the clipboard.

## Not built yet

1. **Directory sync** (`wormhole sync <dir>`): watch a directory and pass on changes while the wormhole is open.
2. **Daemon** (`wormhole daemon`): a local socket that lets editors and desktop scripts start transfers.
3. **Tor** (`--tor`): reach the relays and the other side through Tor.
