#!/bin/sh

# Copyright 2026 The Kubernetes Authors.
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

# Copies files, the shared libraries they need and the dpkg records of the packages they belong to into a new root.
# usage: collect-image-files.sh <root> <file>...

set -eu

root=$1
shift
packages=$(mktemp)
notices=$(mktemp -d)

# Debian bookworm has a merged /usr: /bin, /sbin and /lib* are links into /usr.
for dir in etc proc sys dev run tmp var/lib/dpkg/status.d usr/bin usr/sbin usr/lib; do
    mkdir -p "${root}/${dir}"
done
chmod 1777 "${root}/tmp"
for link in /bin /sbin /lib /lib64 /lib32 /libx32; do
    if [ -L "${link}" ]; then
        target=$(readlink "${link}")
        mkdir -p "${root}/${target}"
        ln -s "${target}" "${root}${link}"
    fi
done
ln -s /proc/mounts "${root}/etc/mtab"
ln -s /run "${root}/var/run"

record_package() {
    # dpkg does not know these files, because package scripts generate them
    case $1 in
    /etc/passwd | /etc/group) owner=base-passwd ;;
    /etc/nsswitch.conf) owner=libc-bin ;;
    /etc/nfs.conf) owner=nfs-common ;;
    /etc/ssl/certs/ca-certificates.crt) owner=ca-certificates ;;
    *)
        # dpkg may know a file by its /usr path or by the path without /usr
        owner=$(dpkg-query -S "$1" 2>/dev/null || dpkg-query -S "${1#/usr}" 2>/dev/null || dpkg-query -S "/usr$1" 2>/dev/null || true)
        # skip lines like "diversion by dash from: /bin/sh"
        owner=$(echo "${owner}" | grep -v '^diversion ' | head -n 1 | cut -d: -f1)
        ;;
    esac
    if [ -z "${owner}" ]; then
        echo "no package found for $1" >&2
        exit 1
    fi
    echo "${owner}" >>"${packages}"
}

copy_file() {
    path=$1
    if [ ! -e "${path}" ]; then
        echo "missing: ${path}" >&2
        exit 1
    fi
    # follow links one step at a time, so that each link and its target both exist in the new root
    while [ -L "${path}" ]; do
        record_package "${path}"
        mkdir -p "${root}$(dirname "${path}")"
        [ -L "${root}${path}" ] || cp -a "${path}" "${root}${path}"
        path=$(cd "$(dirname "${path}")" && realpath --no-symlinks "$(readlink "$(basename "${path}")")")
    done
    record_package "${path}"
    mkdir -p "${root}$(dirname "${path}")"
    [ -e "${root}${path}" ] || cp -a "${path}" "${root}${path}"
}

for file in "$@"; do
    copy_file "${file}"
    case ${file} in
    /bin/* | /sbin/* | /usr/*)
        # Same as ldd, which is a bash script and the base image has no bash.
        # The loader prints "lib => /path (0x..)" and "/path/ld.so (0x..)".
        if ! trace=$(LD_TRACE_LOADED_OBJECTS=1 "${file}"); then
            echo "cannot list the shared libraries of ${file}" >&2
            exit 1
        fi
        if echo "${trace}" | grep 'not found' >&2; then
            echo "missing shared libraries for ${file}" >&2
            exit 1
        fi
        libs=$(echo "${trace}" | grep -oE '/[^ ]+' | sort -u)
        if [ -z "${libs}" ]; then
            echo "no shared libraries found for ${file}" >&2
            exit 1
        fi
        for lib in ${libs}; do
            copy_file "${lib}"
        done
        ;;
    esac
done

# the glibc name service configuration, needed to resolve NFS server names
copy_file /etc/nsswitch.conf
# scanners need both files to match the package records with Debian
copy_file /etc/os-release
copy_file /etc/debian_version

# The base image keeps the notices of its own packages and the shared license texts in an archive.
tar -xzf /usr/share/copyrights.tar.gz -C "${notices}"
mkdir -p "${root}/usr/share"
cp -a "${notices}/usr/share/common-licenses" "${root}/usr/share/common-licenses"

sort -u "${packages}" | while read -r package; do
    dpkg-query -s "${package}" >"${root}/var/lib/dpkg/status.d/${package}"
    notice=/usr/share/doc/${package}/copyright
    [ -e "${notice}" ] || notice=${notices}${notice}
    if [ ! -e "${notice}" ]; then
        echo "no copyright notice found for ${package}" >&2
        exit 1
    fi
    mkdir -p "${root}/usr/share/doc/${package}"
    cp -L "${notice}" "${root}/usr/share/doc/${package}/copyright"
done
rm -rf "${packages}" "${notices}"
echo "packages: $(find "${root}/var/lib/dpkg/status.d" -type f -printf '%f ')"
