# Lastboard Agent Documentation

Lastboard Agent is a small bridge you run next to Docker on another host, so Lastboard can list its containers, read their CPU, memory, details and logs, and start, stop or restart them — without the Docker daemon ever being exposed to the network.

![Lastboard's Docker page: the overview of two hosts, each reached through its own agent — containers, CPU, memory, what Docker holds on disk, and what needs attention](assets/docker-page.png)

## How it fits

```
Lastboard  ── HTTP, bearer token ──▶  Lastboard Agent  ── Unix socket ──▶  Docker
your dashboard                        port 2375, one variable             stays private
```

Exposing a machine's Docker API over TCP hands the keys to that machine to anyone who can reach the port: they can start a privileged container and own it. The agent exists so you never have to. It sits on the remote host, reads the local Docker socket, and answers Lastboard over HTTP with a token on every request.

It is not a general proxy. It is an **allowlist of ten calls**: list containers, read one container's stats, details or logs, read the host's size, read how much disk Docker uses, read which engine runs behind it (Docker or Podman), and start, stop or restart one. The details leave without the values of the environment variables. Anything else is refused, even with a valid token.

It stores nothing and has no configuration files. One environment variable, `TOKEN`, is all it needs, and you can restart or replace it at any time.

## Where to start

- **[Installation](getting-started/installation.md)** — the compose file, the one-line `docker run`, the image tags, and how to run it without root.
- **[API reference](reference/api.md)** — the ten calls, what is dropped from the query string, every status code, and what a leaked token can and cannot do.
- **[Troubleshooting](help/troubleshooting.md)** — what you see when something is wrong, and what causes it.

The other half of the setup lives in Lastboard: adding a host is covered in the [Docker guide](/docs/lastboard/docker/overview/).

![A container's panel on Lastboard's Docker page: its CPU and memory, its health, restart policy, image and published ports, and the buttons that restart or stop it](assets/docker-panel.png)

## What it does not do

- **It does not encrypt.** The agent speaks plain HTTP. Keep it on a network you trust, or put it behind a reverse proxy that terminates TLS.
- **It does not log what it serves.** Its log carries its startup lines, a warning about a weak token when there is one, a line when it cannot reach Docker, and the address of a caller it refused for the token — one line a minute at the most.
- **It does not update itself.** The agent is distributed as a container image: pull the new image and recreate the container.
- **It does not send anything anywhere.** No telemetry, no third parties.

The source and the releases are at [git.codigosh.com/CodigoSH/lastboard-agent](https://git.codigosh.com/CodigoSH/lastboard-agent). Questions and bug reports go to the [support page](https://support.codigosh.com/codigosh/lastboard-agent); a vulnerability follows the [security policy](https://git.codigosh.com/CodigoSH/lastboard-agent/src/branch/main/SECURITY.md).
