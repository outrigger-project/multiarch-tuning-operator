#!/bin/sh

set -eux

#cd /tmp
GOFLAGS='' go install github.com/securego/gosec/v2/cmd/gosec@v2.30.0
gosec -concurrency 1 -severity medium -confidence medium "${@}"
#cd -
