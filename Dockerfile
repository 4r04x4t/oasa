FROM golang:1.24-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=1 go build -tags sqlite_fts5 -o /oasa ./cmd/oasa

FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates ffmpeg \
    && apt-get clean \
    && mkdir -p /data && chown 10001:10001 /data
COPY --from=build /oasa /usr/local/bin/oasa
USER 10001:10001
ENV OASA_STORAGE=/data OASA_LISTEN=127.0.0.1:8000
ENTRYPOINT ["/usr/local/bin/oasa"]
