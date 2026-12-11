# -- Stage 1: Build Go Webapp --
FROM golang:1.26-bookworm AS builder

WORKDIR /app
COPY go.mod ./
RUN go mod download || true
ARG APP_VERSION=dev
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -ldflags "-X gopenvpn/config.Version=${APP_VERSION}" -o /gopenvpn ./cmd/server/main.go

# -- Stage 2: Build AWS SAML-compatible OpenVPN 2.5 (expanded TLS & USER_PASS_LEN buffers) --
FROM ubuntu:22.04 AS openvpn-builder

ENV DEBIAN_FRONTEND=noninteractive
WORKDIR /src

RUN sed -i 's/^# deb-src/deb-src/' /etc/apt/sources.list \
    && sed -i 's/^deb \(.*\)/deb \1\ndeb-src \1/' /etc/apt/sources.list \
    && apt-get update \
    && apt-get install -y dpkg-dev build-essential \
    && apt-get build-dep -y openvpn \
    && apt-get source openvpn

RUN cd openvpn-* \
    && sed -i 's/#define BUF_SIZE_MAX.*/#define BUF_SIZE_MAX (1 << 22)/' src/openvpn/buffer.h \
    && sed -i 's/#define TLS_CHANNEL_BUF_SIZE.*/#define TLS_CHANNEL_BUF_SIZE 65536/' src/openvpn/common.h \
    && sed -i 's/#define USER_PASS_LEN.*/#define USER_PASS_LEN 65536/' src/openvpn/misc.h \
    && sed -i 's/#define OPTION_PARM_SIZE.*/#define OPTION_PARM_SIZE USER_PASS_LEN/' src/openvpn/options.h \
    && sed -i 's/#define OPTION_LINE_SIZE.*/#define OPTION_LINE_SIZE (OPTION_PARM_SIZE * 2)/' src/openvpn/options.h \
    && sed -i 's/#define ERR_BUF_SIZE.*/#define ERR_BUF_SIZE 65536/' src/openvpn/error.h \
    && grep -q "65536" src/openvpn/common.h \
    && grep -q "65536" src/openvpn/misc.h \
    && ./configure --disable-plugin-auth-pam --disable-systemd \
    && make -j"$(nproc)" \
    && cp src/openvpn/openvpn /acvc-openvpn \
    && strip /acvc-openvpn \
    && /acvc-openvpn --show-ciphers > /dev/null

# -- Stage 3: Final Image --
FROM ubuntu:22.04

ENV DEBIAN_FRONTEND=noninteractive
ENV PORT=8080

RUN apt-get update && apt-get install -y \
    curl \
    unzip \
    openssh-client \
    gnupg \
    ca-certificates \
    apt-transport-https \
    iproute2 \
    dbus \
    sudo \
    && mkdir -p /etc/apt/keyrings \
    && curl -fsSL https://swupdate.openvpn.net/repos/openvpn-repo-pkg-key.pub | gpg --dearmor > /etc/apt/keyrings/openvpn.gpg \
    && echo "deb [arch=amd64 signed-by=/etc/apt/keyrings/openvpn.gpg] https://swupdate.openvpn.net/community/openvpn3/repos jammy main" > /etc/apt/sources.list.d/openvpn3.list \
    && apt-get update \
    && apt-get install -y openvpn3 openvpn \
    && curl "https://awscli.amazonaws.com/awscli-exe-linux-x86_64.zip" -o "awscliv2.zip" \
    && unzip awscliv2.zip \
    && ./aws/install \
    && rm -rf awscliv2.zip aws \
    && curl "https://s3.amazonaws.com/session-manager-downloads/plugin/latest/ubuntu_64bit/session-manager-plugin.deb" -o "session-manager-plugin.deb" \
    && dpkg -i session-manager-plugin.deb \
    && rm session-manager-plugin.deb \
    && apt-get remove -y gnupg apt-transport-https unzip \
    && apt-get autoremove -y \
    && apt-get clean \
    && rm -rf /var/lib/apt/lists/*

RUN groupadd -r appgroup && useradd -r -g appgroup appuser

RUN echo "appuser ALL=(ALL) NOPASSWD: /usr/bin/openvpn3, /usr/sbin/openvpn, /usr/local/bin/acvc-openvpn, /usr/bin/dbus-daemon, /usr/bin/dbus-uuidgen, /usr/bin/mknod, /usr/bin/mkdir, /usr/bin/rm, /usr/bin/tee, /sbin/ip, /usr/sbin/ip, /usr/bin/pkill, /bin/kill" > /etc/sudoers.d/appuser \
    && chmod 0440 /etc/sudoers.d/appuser

# Copy AWS-patched OpenVPN binary and Go binary from builders
COPY --from=openvpn-builder /acvc-openvpn /usr/local/bin/acvc-openvpn
COPY --from=builder /gopenvpn /usr/local/bin/gopenvpn
RUN chmod 0755 /usr/local/bin/acvc-openvpn /usr/local/bin/gopenvpn

RUN mkdir -p /data /tmp/vpn /run/dbus \
    && chown -R appuser:appgroup /data /tmp/vpn /run/dbus

EXPOSE $PORT 35001

ENTRYPOINT ["/usr/local/bin/gopenvpn"]
