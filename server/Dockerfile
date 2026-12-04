# Works with both BuildKit/buildx (cross builds via --platform) and the classic builder
# (native build; the deployment host has no buildx).
FROM golang:1.27.4 AS build
ARG TARGETOS
ARG TARGETARCH
ENV CGO_ENABLED=0
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN GOOS=${TARGETOS:-$(go env GOOS)} GOARCH=${TARGETARCH:-$(go env GOARCH)} \
    go build -trimpath -ldflags="-s -w" -o /out/ ./cmd/...

FROM alpine:3.23
RUN mkdir /data && chown 65532:65532 /data && chmod 700 /data
COPY --from=build /out/ /usr/local/bin/
COPY bundle/ /usr/local/share/xpush/
RUN chmod -R a+rX /usr/local/share/xpush
USER 65532:65532
WORKDIR /data
EXPOSE 8443
ENTRYPOINT ["/usr/local/bin/xpush-server"]
