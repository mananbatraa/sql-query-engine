# syntax=docker/dockerfile:1
FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/sqe ./cmd/sqe

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/sqe /usr/local/bin/sqe
COPY examples /examples
WORKDIR /data
ENTRYPOINT ["/usr/local/bin/sqe"]
