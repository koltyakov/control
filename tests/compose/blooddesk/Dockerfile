FROM scratch AS arm64
ADD --checksum=sha256:6316502264d03848cfc07058f03fc284ef7859380a4ab36147a9a81340d1dad4 https://github.com/Dafenxz0/blooddesk/releases/download/v3.5.1/blooddesk-cli-linux-aarch64 /blooddesk-cli

FROM scratch AS amd64
ADD --checksum=sha256:9931b903bccb4331f22f6f511dd3693b3dd2b78edf67203cfe68cdd05b65c845 https://github.com/Dafenxz0/blooddesk/releases/download/v3.5.1/blooddesk-cli-linux-x86_64 /blooddesk-cli

FROM ${TARGETARCH} AS binary

FROM ubuntu:24.04
RUN apt-get update && apt-get install -y --no-install-recommends \
    xvfb xauth xterm xfonts-base libxtst6 libxfixes3 ffmpeg \
    && rm -rf /var/lib/apt/lists/*
COPY --from=binary --chmod=0755 /blooddesk-cli /usr/bin/blooddesk-cli
COPY desktop.sh /desktop.sh
USER ubuntu
WORKDIR /home/ubuntu
CMD ["xvfb-run", "-s", "-screen 0 800x600x24 -nolisten tcp", "sh", "/desktop.sh"]
