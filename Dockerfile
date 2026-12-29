FROM golang:1.25-alpine AS build
WORKDIR /src
COPY go.mod ./
RUN go mod download
COPY . .
# Resolve and record checksums for all direct and transitive dependencies.
# This is required when the source archive does not contain go.sum.
RUN go mod tidy
ARG TARGETARCH=amd64
RUN CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} go build -trimpath -ldflags="-s -w" -o /out/whereisit .

FROM alpine:3.21
RUN apk add --no-cache su-exec
WORKDIR /app
COPY --from=build /out/whereisit /usr/local/bin/whereisit
COPY docker-entrypoint.sh /usr/local/bin/docker-entrypoint.sh
RUN chmod 755 /usr/local/bin/docker-entrypoint.sh && mkdir -p /data
ENV PORT=8080 DB_PATH=/data/catalog.db AUTO_OPEN=false PUID=1000 PGID=1000
EXPOSE 8080
VOLUME ["/data"]
ENTRYPOINT ["/usr/local/bin/docker-entrypoint.sh"]
