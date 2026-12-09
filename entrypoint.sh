#!/usr/bin/env bash

exec \
    /app/bin/telecine \
        serve \
        --host 0.0.0.0 \
        --port 8080 \
        --data-dir /config \
        "$@"
