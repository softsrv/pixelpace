# The backup service: pg_dump from the same Postgres major version as the
# database, plus rclone to copy dumps to S3-compatible object storage.
FROM postgres:17-alpine

RUN apk add --no-cache rclone

COPY --chmod=755 backup-once.sh /usr/local/bin/backup-once
COPY --chmod=755 backup-loop.sh /usr/local/bin/backup-loop

ENTRYPOINT ["backup-loop"]
