FROM golang:1.27.5-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS builder

WORKDIR /project

COPY . .

WORKDIR /project/test/integration

RUN apk --no-cache add build-base && go mod download

CMD ["go", "test", "-v", "-race", "-count=1", "-timeout=10m", "."]
