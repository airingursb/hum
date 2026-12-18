# humd and hum in one small image. Built by deploy/docker-compose.yml; also
# usable on its own: docker build -t hum .
FROM golang:1.23-alpine AS build
WORKDIR /src
ENV CGO_ENABLED=0 GOTOOLCHAIN=local
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/humd ./cmd/humd \
 && go build -trimpath -ldflags "-s -w" -o /out/hum ./cmd/hum

# Alpine with git: the git bridge (POST /imports, /exports) runs the git
# binary. `humd health` is the health check, so no curl.
FROM alpine:3.20
RUN apk add --no-cache git ca-certificates \
 && adduser -D -H -u 65532 -s /sbin/nologin hum \
 && mkdir -p /var/lib/hum/git && chown hum:hum /var/lib/hum/git
COPY --from=build /out/humd /out/hum /usr/local/bin/
ENV HUM_LISTEN=:8080 HUM_GIT_WORKDIR=/var/lib/hum/git
EXPOSE 8080
USER hum:hum
ENTRYPOINT ["humd"]
CMD ["serve"]
