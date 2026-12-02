FROM golang:1.26-bookworm AS go

FROM ubuntu:24.04 AS ceph-base
ARG DEBIAN_FRONTEND=noninteractive
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates curl gnupg \
    && curl -fsSL https://download.ceph.com/keys/release.asc -o /tmp/ceph-release.asc \
    && gpg --show-keys --with-colons /tmp/ceph-release.asc | grep -q '^fpr:::::::::08B73419AC32B4E966C1A330E84AC2C0460F3994:' \
    && gpg --dearmor -o /usr/share/keyrings/ceph-release.gpg /tmp/ceph-release.asc \
    && echo "deb [signed-by=/usr/share/keyrings/ceph-release.gpg] https://download.ceph.com/debian-tentacle/ noble main" > /etc/apt/sources.list.d/ceph.list \
    && rm -f /tmp/ceph-release.asc \
    && rm -rf /var/lib/apt/lists/*

FROM ceph-base AS dev
RUN apt-get update && apt-get install -y --no-install-recommends \
        build-essential git librbd-dev librados-dev \
    && rm -rf /var/lib/apt/lists/*
COPY --from=go /usr/local/go /usr/local/go
ENV PATH="/usr/local/go/bin:${PATH}"
WORKDIR /workspace

FROM dev AS build
COPY go.mod go.sum ./
RUN go mod download
COPY main.go ./
COPY lib ./lib
RUN CGO_ENABLED=1 go build -tags tentacle -o /docker-volume-rbd .

FROM ceph-base AS runtime
RUN apt-get update && apt-get install -y --no-install-recommends \
        ceph-common xfsprogs e2fsprogs kmod \
    && mkdir -p /run/docker/plugins /mnt/volumes /etc/ceph \
    && rm -rf /var/lib/apt/lists/*
COPY --from=build /docker-volume-rbd /docker-volume-rbd
CMD ["/docker-volume-rbd"]
