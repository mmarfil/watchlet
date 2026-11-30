# Watchlet

Watchlet keeps selected Docker Compose services up to date without handing a broad updater control over every container on the host.

If you run a homelab or small server with Compose stacks, you probably have a few services that should track their published image tags and a few services that should not be touched automatically. Watchlet gives you the boring middle path: label the services you want managed, point Watchlet at your Compose files, and let it pull, recreate, clean up, and log exactly what happened.

## What Watchlet does

Watchlet reads one or more explicitly configured Docker Compose files and processes each file as its own Compose project.

For services labeled `watchlet.enable=true`, Watchlet:

1. resolves the service image through Docker Compose
2. records the current local image identity
3. runs `docker compose pull` for that service
4. records the image identity again
5. recreates the service when the identity changed
6. removes only the old image IDs from services it successfully updated

Watchlet is intentionally narrow:

- Docker Compose files only.
- Explicit Compose paths only; no project discovery.
- Explicit opt-in only via `watchlet.enable=true`.
- Registry-backed `image:` services are update candidates.
- Services with `build:` are skipped and logged, even if they also define `image:`.
- Cleanup is targeted; Watchlet does not run broad `docker image prune`.
- Logs are plain key-value lines for easy Docker log inspection.

## Quick Docker Compose setup

Run Watchlet as a small sidecar service with access to Docker and read-only access to the Compose projects you want it to manage:

```yaml
services:
  watchlet:
    image: ghcr.io/mmarfil/watchlet:latest
    container_name: watchlet
    restart: unless-stopped
    volumes:
      # Required: lets Watchlet call Docker and Docker Compose on the host.
      - /var/run/docker.sock:/var/run/docker.sock

      # Mount each Compose project directory read-only, at the same path
      # inside Watchlet as on the host (see below for why).
      - /Volumes/Docker/Media:/Volumes/Docker/Media:ro
      - /Volumes/Docker/System:/Volumes/Docker/System:ro
      - ./watchlet-state:/state
    environment:
      # Paths to the Compose files mounted above.
      # Separate multiple Compose files with commas.
      WATCHLET_COMPOSE: /Volumes/Docker/Media/docker-compose.yml,/Volumes/Docker/System/docker-compose.yml
      WATCHLET_INTERVAL: 24h
      WATCHLET_RESULT_FILE: /state/last-pass.json
    labels:
      # Optional: lets Watchlet update its own image too.
      - watchlet.enable=true
```

Mount every Compose project folder into Watchlet at the same path it has on the host. Docker Compose runs inside Watchlet, so it works out relative bind sources such as `./watchlet-state` and the default project name from the path Watchlet sees, then sends them to Docker on the host; at any other path a recreate can mount the wrong host folders or create the service under a different project name. Other mount layouts are not supported.

The published image includes the `watchlet` binary plus Docker CLI and the Docker Compose plugin, because Watchlet performs updates by calling `docker compose` against the mounted Docker socket.

The `watchlet.enable=true` label on the Watchlet service lets Watchlet update itself. Watchlet handles its own service last, after the rest of the pass is finished, because recreating itself restarts the updater. It cannot safely recreate its own container from inside that container, so it starts a short-lived helper container named after its own container with `-self-update` appended (for example `watchlet-self-update`) from its current image, with the same mounts, which runs the same `docker compose up` for the Watchlet service. The new Watchlet logs the helper's result as `operation=self-update` on its next pass, removes the helper, and removes the previous Watchlet image. If a self-update ever leaves Watchlet stopped, `docker logs watchlet-self-update` shows what Compose reported. No extra configuration is needed, but self-update requires the Docker socket mounted as shown above; if Watchlet reaches Docker over the network through `DOCKER_HOST`, for example via a socket proxy, it logs the self-update as failed and you update it by hand. Don't use the `<container name>-self-update` name for your own containers. If you prefer to update Watchlet manually, omit that label and run `docker compose pull watchlet && docker compose up -d watchlet` when you want a new version.

Then opt in individual services inside those Compose files:

```yaml
services:
  app:
    image: ghcr.io/example/app:latest
    labels:
      watchlet.enable: "true"
```

List-style labels also work:

```yaml
services:
  app:
    image: ghcr.io/example/app:latest
    labels:
      - watchlet.enable=true
```

Local builds are not supported. Services that define `build:` are skipped and reported, even when they also define `image:`.

## Upgrading from a version without the self-update helper

Watchlet versions released before the self-update helper recreate themselves from inside their own container, which leaves Watchlet stopped. The old version performs the upgrade, so the first update to a version with the helper can still leave Watchlet stopped once. To avoid that, update Watchlet by hand that one time, from the directory of its Compose file:

```sh
docker compose pull watchlet && docker compose up -d watchlet
```

If Watchlet is already stopped after that upgrade, the same command starts the new version. There is no `watchlet-self-update` container to inspect in this case, because the old version never creates one. Later self-updates go through the helper.

## Configuration

Watchlet supports environment variables for container use and CLI flags for local/manual runs. CLI flags override environment variables.

| Setting | CLI | Environment | Default |
| --- | --- | --- | --- |
| Compose files | `--compose PATH` repeated | `WATCHLET_COMPOSE=/path/a.yml,/path/b.yml` | required |
| Interval | `--interval DURATION` | `WATCHLET_INTERVAL=24h` | `24h` |
| Latest pass result | `--result-file PATH` | `WATCHLET_RESULT_FILE=/state/last-pass.json` | disabled |
| One-shot mode | `--once` | none | interval mode |
| Force recreate | `--force` with `--once` | none | disabled |

Durations use Go duration syntax: `24h`, `1h`, `30m`, and so on.

`WATCHLET_COMPOSE` is a comma-separated list. `--compose` may be repeated:

```sh
watchlet --once \
  --compose /Volumes/Docker/Media/docker-compose.yml \
  --compose /Volumes/Docker/System/docker-compose.yml
```

## CLI examples

Run one update pass and exit:

```sh
watchlet --once --compose /Volumes/Docker/Media/docker-compose.yml
```

Run one forced pass. Force mode still respects labels and skips `build:` services, but recreates selected `image:` services after pulling even when the image identity is unchanged. Watchlet's own service is the exception: it is recreated only when its image changed, because a forced self-recreate would start a new Watchlet that runs the same forced pass again:

```sh
watchlet --once --force --compose /Volumes/Docker/Media/docker-compose.yml
```

Run continuously on the default 24-hour interval:

```sh
watchlet --compose /Volumes/Docker/Media/docker-compose.yml
```

Run continuously with environment configuration:

```sh
WATCHLET_COMPOSE=/Volumes/Docker/Media/docker-compose.yml,/Volumes/Docker/System/docker-compose.yml \
WATCHLET_INTERVAL=24h \
watchlet
```

## How Watchlet handles Compose projects

Watchlet passes each configured Compose file to Docker Compose with that file’s directory as the project directory. For example, `/Volumes/Docker/Media/docker-compose.yml` runs with `/Volumes/Docker/Media` as the Compose project directory. This keeps stack-local `.env` files and Compose interpolation aligned with normal Compose behavior.

For image identity checks, Watchlet resolves the effective image reference with Docker Compose config output before running `docker image inspect`. It does not parse `docker compose pull` prose to decide whether an update occurred.

If a registry refuses a pull with its `toomanyrequests` rate-limit error, Watchlet waits and tries again up to three times (after 5, 15, and 45 seconds), logging each retry as `status=retrying reason=registry-rate-limited`, before it reports the pull as failed. Other pull errors fail right away.

If one Compose file or service fails, Watchlet logs the failure, continues with the remaining configured Compose files, and reports a failed final summary for that pass.

When a result path is configured, Watchlet atomically replaces that JSON file after each completed pass with its timestamps, status, and summary counts. It remains disabled by default and contains no command diagnostics or credentials. A self-update may stop the old process before it writes the result; the newly started Watchlet records the next completed pass.

## Logs

Watchlet emits key-value logs such as:

```text
level=INFO msg=watchlet action=service-selected compose=/Volumes/Docker/Media/docker-compose.yml service=app image=ghcr.io/example/app:latest
level=INFO msg=watchlet action=action-result operation=pull compose=/Volumes/Docker/Media/docker-compose.yml service=app status=ok
level=INFO msg=watchlet action=cleanup compose=/Volumes/Docker/Media/docker-compose.yml service=app image_id=sha256:old status=ok
```

Read logs with your normal container log tooling, for example `docker logs watchlet` or `docker compose logs watchlet`. Command failures include the failing layer, compose path, service when applicable, and Docker/Compose diagnostics when available, including captured stdout/stderr from Docker or Compose.

## Open source, but intentionally not collaborative

Watchlet is open source so you can read it, trust it, copy it, and run it without mystery.

It is not set up as a contribution-driven project. That is on purpose, and not meant to be unfriendly. The whole point is to keep Watchlet dumb, small, and easy to reason about. More features, more knobs, and more edge cases would quickly turn it into the kind of tool this project is trying not to be.

If Watchlet is almost what you want but not quite, please fork it and make it your own. Add notifications, dashboards, policies, plugins, a mascot, whatever makes your setup happy. This version is just going to stay boring.

## What Watchlet is not

Watchlet is not an orchestrator, dashboard, notification system, registry client, or local build system. It is a small updater for explicitly selected Docker Compose `image:` services.
