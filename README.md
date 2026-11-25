# vela

Pure-CPU, self-contained local Markdown retrieval tool written in Go.

## Development (Docker)

All build, test, and runtime workflows run through Docker (`docker/`):

```bash
# Run tests with race detector
docker compose -f docker/docker-compose.yml run --rm dev go test -race ./...

# Build binary locally inside the dev container
docker compose -f docker/docker-compose.yml run --rm dev go build -o bin/vela ./cmd/vela

# Build the production runtime image
docker build -f docker/Dockerfile -t vela:dev .
```
