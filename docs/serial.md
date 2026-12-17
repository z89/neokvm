# serial

the console may be wired to a running machine, so the rules below hold in the code and must stay.

## rules

1. only the configured device path is opened.
2. the port is open only while a console client is connected, and closes when the last one leaves (`--serial-hold` keeps it open).
3. an exclusive non-blocking `flock` is taken right after open. if another program holds it, the port is closed again and reported as in use. the server never waits for the lock.
4. raw 8N1, no flow control, the configured baud. no break is ever sent.
5. the server never writes a byte of its own to the port. it writes only bytes from an armed client.
6. every connection starts view only. it is armed after it sends `{"type":"arm"}`, and `{"type":"disarm"}` undoes that. bytes from an unarmed connection are dropped.
7. output goes to every client. the last 64KiB is kept while the port is open and replayed to a client that joins.
8. a read error or a removed device closes the port and tells the clients. it is reopened only when a client reconnects or asks, never in a retry loop.

the page arms itself, so keys typed in the console pane go straight to the target.

## history

with `--serial-log-dir` set, output is written to one file per run of the target. the recorder holds no text of any operating system and treats the port as a stream of bytes.

- a power report from a hardware signal (`Hub.SetPower`, to be fed by the power LED input of the control board) ends a log at power off and starts the next at power on. this works for any target.
- marks are optional, for a target whose console text is known. a line that matches `--serial-start-mark` starts a new log and moves to the new file. a line that matches `--serial-end-mark` closes the log. a mark printed within 3s of typed input counts as command output and is ignored.
- with no power report and no marks, the history is one continuous file.
- after a log has ended, output is held back until 16 printable characters arrive, so stray bytes from a port losing power do not start a log.

marks for a linux target that prints kernel messages on its serial console.

```
--serial-start-mark '\[ *\d+\.\d{6}\] Linux version \d' --serial-end-mark '\[ *\d+\.\d{6}\] reboot: (Power down|System halted)'
```
