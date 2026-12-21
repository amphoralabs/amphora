#!/usr/bin/env bash
# Runs the audit record's Object Lock tests against a real, throwaway MinIO
# server in Docker. The container is removed afterwards, whatever the result.
# Arguments, when given, replace the default `go test` arguments.
set -euo pipefail

image="${MINIO_IMAGE:?MINIO_IMAGE must name the MinIO server image}"
name="amphora-objectlock-$$"
user="amphora"
pass="$(head -c 24 /dev/urandom | od -An -tx1 | tr -d ' \n')"

cleanup() { docker rm -f "$name" >/dev/null 2>&1 || true; }
trap cleanup EXIT

docker run -d --name "$name" -p 127.0.0.1::9000 \
  -e MINIO_ROOT_USER="$user" -e MINIO_ROOT_PASSWORD="$pass" \
  "$image" server /data >/dev/null
port="$(docker port "$name" 9000/tcp | head -1 | sed 's/.*://')"
endpoint="127.0.0.1:${port}"

for _ in $(seq 1 60); do
  if curl -fsS "http://${endpoint}/minio/health/ready" >/dev/null 2>&1; then
    break
  fi
  sleep 1
done
curl -fsS "http://${endpoint}/minio/health/ready" >/dev/null || {
  docker logs "$name"
  echo "MinIO did not become ready" >&2
  exit 1
}

args=("$@")
if [ ${#args[@]} -eq 0 ]; then
  args=(./internal/audit/ ./cmd/amphora-audit/ -run ObjectLock -count=1 -v)
fi
AMPHORA_TEST_S3_ENDPOINT="$endpoint" \
AMPHORA_TEST_S3_ACCESS_KEY="$user" \
AMPHORA_TEST_S3_SECRET_KEY="$pass" \
AMPHORA_TEST_S3_REQUIRED=1 \
  go test "${args[@]}"
