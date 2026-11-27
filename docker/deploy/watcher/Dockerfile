FROM node:22-slim

RUN apt-get update \
    && apt-get install -y --no-install-recommends git ca-certificates \
    && rm -rf /var/lib/apt/lists/*

COPY kb-watch.mjs /opt/kb-watch/kb-watch.mjs

ENTRYPOINT ["node", "/opt/kb-watch/kb-watch.mjs"]
