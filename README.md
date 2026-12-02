# bg-ser-tui

A terminal UI to see what is running on your machine:

- **Docker** – running containers (`docker ps`), with details and logs
- **Services** – running systemd services (system and user), grouped by source
  (`external` = third-party/unpackaged, `package` = distro, `runtime` = transient)
- **Ports** – listening TCP/UDP sockets and the process behind them

## Install

Requires Go (`sudo dnf install golang`).

```bash
make install                    # installs to ~/.local/bin (no sudo)
sudo make install PREFIX=/usr/local   # system-wide
make uninstall
```

Then run `bg-ser-tui`. Run with `sudo` to see process names for sockets owned by other users.

## Keys

| Key | Action |
|---|---|
| `tab` / `1` `2` `3` | switch tab |
| `↑` `↓` | move |
| `enter` / `d` | details for the selected row |
| `L` | logs (Docker, Services) |
| `s` | cycle source filter (Services) |
| `/` | text filter, `esc` clears |
| `r` | refresh (nothing refreshes automatically) |
| `q` | quit (`esc` leaves a details pane) |

## Notes

- Package/vendor detection uses `rpm`; without it, a path heuristic is used.
- Service logs need read access to the journal (`systemd-journal` group).
