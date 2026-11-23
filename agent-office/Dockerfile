FROM node:24-bookworm-slim

RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates curl tini \
    && rm -rf /var/lib/apt/lists/*

# Multica CLI: same approach as the repo-root Dockerfile (official installer, unpinned, latest release).
RUN curl -fsSL https://raw.githubusercontent.com/multica-ai/multica/main/scripts/install.sh | bash \
    && M="$(command -v multica || find / -xdev -type f -name multica -perm -u+x 2>/dev/null | head -n1)" \
    && [ -n "$M" ] \
    && { [ "$M" = /usr/local/bin/multica ] || install -m 0755 "$M" /usr/local/bin/multica; } \
    && multica --version

# Non-root; /data holds the small state files (looks, acks, meetings). Mount a volume there to keep them.
RUN useradd -m -u 1001 -s /bin/bash office \
    && mkdir -p /app /data \
    && chown office:office /data

WORKDIR /app
COPY server.mjs actions.mjs admin.mjs context.mjs demo.mjs history.mjs manage.mjs meetings.mjs readonly.mjs today.mjs package.json login.html ./
COPY public ./public
COPY entrypoint.sh /usr/local/bin/entrypoint.sh
RUN chmod 0755 /usr/local/bin/entrypoint.sh

ENV HOST=0.0.0.0 PORT=3000 COOKIE_SECURE=1 \
    LOOK_FILE=/data/looks.json \
    ACK_FILE=/data/acks.json \
    MEETING_FILE=/data/meetings.json

USER office
EXPOSE 3000
ENTRYPOINT ["/usr/bin/tini", "--", "/usr/local/bin/entrypoint.sh"]
