FROM golang:1.25-alpine AS builder

WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 go build -o coolbot-exporter ./cmd/coolbot-exporter \
 && CGO_ENABLED=0 go build -o coolbot-mcp ./cmd/coolbot-mcp

FROM alpine:3.20
RUN apk --no-cache add ca-certificates

WORKDIR /app
COPY --from=builder /app/coolbot-exporter /app/coolbot-mcp ./

EXPOSE 9120
# coolbot-mcp over HTTP (MCP_HTTP_MODE=true). No login: publish on loopback
# or the tailnet only.
EXPOSE 8096

# The exporter by default; run the MCP server with
#   entrypoint: ["./coolbot-mcp"]
ENTRYPOINT ["./coolbot-exporter"]
