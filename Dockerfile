FROM node:24-slim AS web
WORKDIR /web
COPY web/package.json web/package-lock.json ./
RUN npm ci --no-audit --no-fund
COPY web/ ./
RUN npm run build

FROM golang:1.27.4-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
COPY --from=web /web/dist ./web/dist
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/ ./cmd/ccc ./cmd/corpusapp && mkdir /out/data

FROM alpine:3.22
RUN adduser -D -u 10001 ccc
COPY --from=build /out/ccc /out/corpusapp /app/
COPY --from=build --chown=10001:10001 /out/data /data
COPY corpus/scenarios /app/corpus/scenarios
USER 10001
WORKDIR /app
ENTRYPOINT ["/app/ccc"]
