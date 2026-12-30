FROM ubuntu:24.04

ENV DEBIAN_FRONTEND=noninteractive
ENV container=docker

RUN apt-get update && apt-get install -y --no-install-recommends \
    ca-certificates \
    curl \
    docker.io \
    docker-compose-v2 \
    gnupg \
    iptables \
    iproute2 \
    openssh-server \
    smartmontools \
    sudo \
    systemd \
    systemd-sysv \
    ufw \
    && rm -rf /var/lib/apt/lists/*

RUN (userdel -r ubuntu 2>/dev/null || true) \
    && (groupdel ubuntu 2>/dev/null || true) \
    && (getent group realmkeep >/dev/null 2>&1 || groupadd -g 1000 realmkeep) \
    && (id -u realmkeep >/dev/null 2>&1 || useradd -m -u 1000 -g 1000 -s /bin/bash realmkeep) \
    && usermod -aG docker realmkeep \
    && mkdir -p /var/run/sshd /etc/realmkeep /var/lib/realmkeep /srv/realmkeep/games /srv/realmkeep/backups /home/realmkeep/.ssh \
    && chown -R 1000:1000 /etc/realmkeep /var/lib/realmkeep /srv/realmkeep /home/realmkeep/.ssh \
    && chmod 0700 /home/realmkeep/.ssh

COPY bin/realmkeep /usr/local/bin/realmkeep
RUN chmod 0755 /usr/local/bin/realmkeep

COPY dev/e2e-host/realmkeep.service /etc/systemd/system/realmkeep.service
RUN chmod 0644 /etc/systemd/system/realmkeep.service \
    && systemctl enable ssh \
    && systemctl enable docker \
    && systemctl enable realmkeep.service

VOLUME ["/var/lib/docker", "/var/lib/containerd"]

STOPSIGNAL SIGRTMIN+3
EXPOSE 22 8080

CMD ["/lib/systemd/systemd"]
