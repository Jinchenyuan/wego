FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
COPY rpc/go.mod rpc/go.sum ./rpc/
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/http-server ./examples/http-server

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/http-server /http-server
USER nonroot:nonroot
EXPOSE 8080
ENTRYPOINT ["/http-server"]
