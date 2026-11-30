# ---- build -----------------------------------------------------------------
FROM golang:1.27.2-bookworm AS build

WORKDIR /src

# No third-party modules, so nothing to download and nothing to verify against a
# registry: the build works the same offline.
COPY go.mod ./
COPY . .

ARG VERSION=dev
ENV CGO_ENABLED=0 GOOS=linux
RUN go build -trimpath -ldflags "-s -w -X main.Version=${VERSION}" \
    -o /out/inbox .

# ---- runtime ---------------------------------------------------------------
# A static binary on distroless: no shell, no package manager, nonroot.
FROM gcr.io/distroless/static-debian12:nonroot

COPY --from=build /out/inbox /usr/local/bin/inbox

ENV HOST=0.0.0.0 \
    PORT=8080 \
    ENV=production \
    INBOX_BACKEND=upstash

EXPOSE 8080
USER nonroot:nonroot
ENTRYPOINT ["/usr/local/bin/inbox"]
