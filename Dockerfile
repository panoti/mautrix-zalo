FROM golang:1.27-alpine AS build
RUN apk add --no-cache build-base git
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG TAG=unknown COMMIT=unknown BUILD_TIME=unknown
# goolm: encryption in Go instead of the C library olm. SQLite, part of the framework, still needs C.
RUN CGO_ENABLED=1 GOEXPERIMENT=jsonv2 go build -trimpath -tags goolm \
    -ldflags "-s -w -X main.Tag=$TAG -X main.Commit=$COMMIT -X main.BuildTime=$BUILD_TIME" \
    -o /mautrix-zalo ./cmd/mautrix-zalo

FROM alpine:3.24
RUN apk add --no-cache ca-certificates ffmpeg tzdata
COPY --from=build /mautrix-zalo /usr/bin/mautrix-zalo
USER 1337:1337
ENTRYPOINT ["/usr/bin/mautrix-zalo", "--no-update", "-c", "/config.yaml"]
