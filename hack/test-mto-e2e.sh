#!/bin/bash
# Shared by FIPS and non-FIPS CI; cluster provisioning verifies node FIPS mode.
set -euo pipefail

export CLEANUP=true
USE_OLM=true ./hack/deploy-and-e2e.sh
USE_OLM=false ./hack/deploy-and-e2e.sh
