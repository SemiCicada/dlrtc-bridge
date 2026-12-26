FROM golang:alpine AS builder

WORKDIR /src
ENV CGO_ENABLED=0
ENV GOTOOLCHAIN=auto

COPY go.mod go.sum ./
RUN go mod download

COPY main.go api.go dlrtc.go rtsp.go ./
RUN go build -trimpath -ldflags="-s -w" -o /out/dlrtc-bridge .

FROM alpine:3.21

RUN apk add --no-cache ca-certificates jq tzdata

COPY --from=builder /out/dlrtc-bridge /usr/local/bin/dlrtc-bridge
COPY run.sh /run.sh
RUN chmod +x /run.sh

CMD ["/run.sh"]
