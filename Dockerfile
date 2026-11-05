FROM golang:1.27.3-alpine3.24 AS builder

WORKDIR /app
COPY go.mod .
COPY go.sum .
RUN go mod download
COPY . .
ENV GOCACHE=/root/.cache/go-build
RUN --mount=type=cache,target="/root/.cache/go-build" go generate
RUN --mount=type=cache,target="/root/.cache/go-build" go build -o /vpub main.go

FROM alpine:20260805

COPY --from=builder /vpub /vpub
EXPOSE 8080
ENTRYPOINT ["/vpub"]
