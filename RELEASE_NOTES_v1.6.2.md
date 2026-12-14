**Built with Go 1.27.5**

### Security
- Built with Go 1.27.5, which fixes GO-2026-7052: excessive CPU use in Go's reverse proxy, which the agent uses to reach the Docker daemon, when the daemon side sends a very large number of trailers. The container image is built with it.
