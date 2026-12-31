# syntax=docker/dockerfile:1
FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/dinnerrecs ./cmd/dinnerrecs

# Stateless: everything lives in PostgreSQL (DATABASE_URL).
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/dinnerrecs /dinnerrecs
ENV PORT=8080 \
    RETRAIN_DAY=sunday \
    RETRAIN_HOUR=3
EXPOSE 8080
HEALTHCHECK --interval=1m --timeout=5s --start-period=90s CMD ["/dinnerrecs", "healthcheck"]
ENTRYPOINT ["/dinnerrecs"]
CMD ["serve"]
