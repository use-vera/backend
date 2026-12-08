# Local development database: official Postgres plus PostGIS from the
# Postgres project's own package repository. The postgis/postgis image has no
# arm64 build, so it can't run natively on Apple Silicon.
FROM postgres:17
RUN apt-get update \
 && apt-get install -y --no-install-recommends postgresql-17-postgis-3 \
 && rm -rf /var/lib/apt/lists/*
