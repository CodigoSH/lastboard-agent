**The log names whoever calls without the right token**

### Added
- The log names the address of a caller refused for the token: `refused a request without the right token from …`, once a minute at the most, with how many were left out. It never carries the token or the path that was tried, and it blocks nobody. Behind a reverse proxy the address is the proxy's.

### Changed
- The security policy and the README count the ten calls the agent allows, and say that the agent does not encrypt: keep its port on a network you trust, or put it behind a reverse proxy that terminates TLS.
