# Source this file to get a toolchain that can build the repo offline:
#   source ./scripts/testenv.sh
# - ucrt64 gcc/pkg-config + opus (audio cgo)
# - local libdave stub (discord E2EE cgo; stub is test-only, see local-dave-stub)
# - goproxy.cn for any remaining module downloads
STUB_DIR="D:/userfeedback/workspace/11-30/43570/A/attempt-1/local-dave-stub"
export PATH="/c/msys64/ucrt64/bin:$PATH"
export PKG_CONFIG_PATH="C:\\msys64\\ucrt64\\lib\\pkgconfig;${STUB_DIR}\\lib\\pkgconfig"
export GOPROXY="https://goproxy.cn,direct"
export CGO_ENABLED=1
