# Runtime image for the Academic server. The binary is cross-compiled beforehand (see deploy.md),
# so building this image needs no compiler on the host.
FROM alpine:3.20

RUN adduser -D -H -u 10001 academic
COPY academic-server /app/academic-server

USER academic
WORKDIR /app
EXPOSE 8080

# TLS is terminated by Caddy; the server speaks plain HTTP on the private network only.
ENTRYPOINT ["/app/academic-server", "-https", "", "-http", ":8080", "-trust-proxy", \
            "-db", "/data/academic.db", "-logs", "/data/logs", "-static", "/app/static", \
            "-backups", "/data/backups"]

HEALTHCHECK --interval=60s --timeout=5s --start-period=10s \
    CMD wget -q -O /dev/null http://127.0.0.1:8080/status.html || exit 1
