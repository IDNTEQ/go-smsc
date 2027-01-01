FROM golang:1.27-alpine AS builder
WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -o /mock-smsc ./cmd/mock-smsc

FROM alpine:3.25
COPY --from=builder /mock-smsc /usr/local/bin/mock-smsc
EXPOSE 2775 8090
# Options given to the container are added; a repeated option replaces the one here.
ENTRYPOINT ["mock-smsc", "-host", "0.0.0.0", "-http", "0.0.0.0:8090"]
