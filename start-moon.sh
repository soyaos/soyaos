#!/bin/bash
set -e

moon_dir="$(cd -P "$(dirname "$0")" && pwd)"
source "$HOME/workspace/soyaos/soyaos/.env"
: "${SOYA_MODEL_API_KEY:?Set SOYA_MODEL_API_KEY in the SoyaOS model configuration}"
: "${SOYA_MODEL_BASE_URL:?Set SOYA_MODEL_BASE_URL in the SoyaOS model configuration}"
: "${SOYA_MODEL_DEFAULT:?Set SOYA_MODEL_DEFAULT in the SoyaOS model configuration}"
export SOYA_MODEL_API_KEY SOYA_MODEL_BASE_URL SOYA_MODEL_DEFAULT

cd "$moon_dir"
exec ./soya moon start "$@"
