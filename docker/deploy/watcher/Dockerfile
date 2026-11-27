FROM node:22-slim

RUN apt-get update \
    && apt-get install -y --no-install-recommends git ca-certificates \
    && rm -rf /var/lib/apt/lists/*

COPY ignore.mjs kb-watch.mjs /opt/kb-watch/

ENTRYPOINT ["node", "/opt/kb-watch/kb-watch.mjs"]
