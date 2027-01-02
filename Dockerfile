# Copyright 2020 The Kubernetes Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

FROM registry.k8s.io/build-image/debian-base:bookworm-v1.0.8 AS deps

RUN apt update && apt upgrade -y && apt-mark unhold libcap2 && clean-install ca-certificates mount nfs-common netbase tar gzip

# Collect only what the driver runs, and the shared libraries it needs:
# - mount and umount, and the NFS mount helpers
# - rpc.statd for NFSv3 locking: mount.nfs starts it with start-statd, a shell script that uses flock and cat
# - tar and gzip for snapshots: tar runs gzip through sh
# The dpkg record of each package a file comes from is kept, so that vulnerability scanners still see it.
COPY hack/collect-image-files.sh /collect-image-files.sh
RUN /collect-image-files.sh /rootfs \
        /bin/mount /bin/umount /sbin/mount.nfs /sbin/mount.nfs4 /sbin/umount.nfs /sbin/umount.nfs4 \
        /sbin/rpc.statd /usr/sbin/start-statd /usr/bin/flock /bin/cat /var/lib/nfs /etc/nfs.conf \
        /bin/tar /bin/gzip /bin/sh \
        /etc/netconfig /etc/protocols /etc/services /etc/passwd /etc/group /etc/ssl/certs/ca-certificates.crt

FROM scratch
ARG ARCH
ARG binary=./bin/${ARCH}/nfsplugin
COPY --from=deps /rootfs /
COPY ${binary} /nfsplugin

ENTRYPOINT ["/nfsplugin"]
