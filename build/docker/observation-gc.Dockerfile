FROM --platform=${BUILDPLATFORM} golang:1.22 AS builder
ARG TARGETOS
ARG TARGETARCH
WORKDIR /workspace
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/observation-gc/ cmd/observation-gc/
COPY internal/evidencestore/ internal/evidencestore/
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} \
    go build -o /out/observation-gc ./cmd/observation-gc

FROM gcr.io/distroless/static:nonroot
COPY --from=builder /out/observation-gc /observation-gc
USER 65532:65532
ENTRYPOINT ["/observation-gc"]
