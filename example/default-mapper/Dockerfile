FROM golang:1.27.5-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS builder

WORKDIR /project

COPY . .

WORKDIR /project/example/default-mapper

RUN go mod download
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o example main.go

FROM alpine:3.24@sha256:f59abe656b692d901e184be3445e084786602108599d2a51d229c0f5a48c71bf

WORKDIR /app

RUN apk --no-cache add ca-certificates

COPY --from=builder --chmod=0555 /project/example/default-mapper/example ./example
COPY --from=builder --chmod=0444 /project/example/default-mapper/config.yml ./config.yml

USER 65532:65532

ENTRYPOINT ["./example"]
