FROM scratch AS arm64
ADD --checksum=sha256:657610f36a2c0b04148a651f2f1308f58ef304e11f2991a4b7e0ad2207db1bce https://github.com/anomalyco/blood/releases/download/v0.0.28/blood-0.0.28-linux-arm64.tar.gz /blood.tar.gz

FROM scratch AS amd64
ADD --checksum=sha256:6722f48ec0407017595c0539682077132385607710f1657e3766884a6483365b https://github.com/anomalyco/blood/releases/download/v0.0.28/blood-0.0.28-linux-x86_64.tar.gz /blood.tar.gz

FROM ${TARGETARCH} AS compiler

FROM ubuntu:24.04 AS build
RUN apt-get update && apt-get install -y --no-install-recommends \
    ca-certificates clang lld git python3 libpipewire-0.3-dev libsystemd-dev
COPY --from=compiler /blood.tar.gz /
RUN mkdir /blood && tar xzf /blood.tar.gz -C /blood
ADD --checksum=sha256:0f3ade9f198de1ca3c30087f3cda8c6e27ebfed91e699ab95dfa22aab1e672d9 https://codeload.github.com/Dafenxz0/blooddesk/tar.gz/refs/tags/v4.1.0 /source.tar.gz
COPY examples/blooddesk/prepare.py /
RUN tar xzf source.tar.gz && python3 prepare.py blooddesk-4.1.0 /prepared
WORKDIR /prepared
RUN /blood/blood build --release --opt z -o /blooddesk-control

FROM ubuntu:24.04 AS desktop
RUN apt-get update && apt-get install -y --no-install-recommends \
    xvfb xauth xterm xfonts-base libxtst6 libxfixes3 ffmpeg curl socat \
    && rm -rf /var/lib/apt/lists/*
COPY --from=build /blooddesk-control /usr/bin/blooddesk-control
COPY --from=build /prepared/LICENSE /usr/share/doc/blooddesk-control/LICENSE
COPY --from=control-node /usr/local/bin/control /usr/local/bin/control
COPY tests/compose/blooddesk/desktop.sh /desktop.sh
USER ubuntu
WORKDIR /home/ubuntu
