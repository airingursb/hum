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

# distroless: no shell, no package manager; `humd health` is the health check.
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/humd /out/hum /usr/local/bin/
ENV HUM_LISTEN=:8080
EXPOSE 8080
USER nonroot:nonroot
ENTRYPOINT ["humd"]
CMD ["serve"]
