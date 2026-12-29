FROM sbi-ecs:patroni
USER root
RUN apk add --no-cache openssh-server openssh-client openrc iproute2 iptables bash coreutils tar curl util-linux \
    && mkdir -p /run/openrc && touch /run/openrc/softlevel \
    && echo "root:$(head -c 32 /dev/urandom | base64)" | chpasswd
HEALTHCHECK NONE
ENTRYPOINT ["/bin/sh"]
