# Build context is the repo root: docker build -f test/e2e/stubmodel/Dockerfile .
# --build-arg PROGRAM=registry builds the e2e suite's registry instead.
FROM golang:1.26.12@sha256:b389319712b35c8e40ee49250690de4f8b586303b7e0267783a32352f12af71c AS builder
WORKDIR /workspace
ARG PROGRAM=stubmodel
COPY go.mod go.mod
COPY go.sum go.sum
COPY test/e2e/${PROGRAM}/ test/e2e/${PROGRAM}/
RUN CGO_ENABLED=0 go build -o stubmodel ./test/e2e/${PROGRAM}

FROM gcr.io/distroless/static:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
# Set to build a server that fails every request but the gate's.
ARG FAIL_REQUESTS=
ENV STUB_FAIL_REQUESTS=${FAIL_REQUESTS}
COPY --from=builder /workspace/stubmodel /stubmodel
USER 65532:65532
ENTRYPOINT ["/stubmodel"]
