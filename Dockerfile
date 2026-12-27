FROM golang:1.24-alpine AS build

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/colloquy .

FROM alpine:3.21

RUN apk add --no-cache ca-certificates

COPY --from=build /out/colloquy /usr/local/bin/colloquy

USER 65532:65532
EXPOSE 8737

ENTRYPOINT ["/usr/local/bin/colloquy"]
