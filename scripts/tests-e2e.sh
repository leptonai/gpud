#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright (c) 2024 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

set -xue

# do not mask errors in a pipeline
set -o pipefail

# treat unset variables as an error
set -o nounset

# exit script whenever it errs
set -o errexit

if ! [[ "$0" =~ scripts/tests-e2e.sh ]]; then
    echo "must be run from root"
    exit 255
fi

make all
pushd ./e2e
GPUD_BIN=../bin/gpud go test -v
popd
