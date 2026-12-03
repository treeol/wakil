// gpu-probe: the ROCm compute probe shipped in the wakil ROCm sandbox
// image (v0.8.21 F4). Compiled at image-build time (out of the ROCm
// toolchain in the image); the shipped image carries the compiled binary.
// It does the smallest meaningful GPU compute check: a vector-add kernel
// over 256 floats, verifying the checksum on the host. Success = exit 0
// and the printed checksum matches (rocminfo alone proves as little as
// device visibility; this proves compute).
//
// Compiler note (open risk 6 in docs/plans/0.8.21-gpu.md): this needs
// hipcc + HIP headers inside the image. The Dockerfile.rocm stage
// compiles it with `hipcc` from amdrocm-llvm10.2's toolchain; if the
// toolchain does not ship hipcc/headers, the build fails and docs/plans
// risk 6 is resolved as "amdrocm-core10.2 headers needed" there.

#include <hip/hip_runtime.h>
#include <cstdio>
#include <cstdlib>

constexpr size_t kN = 256;

__global__ void vector_add(const float* a, const float* b, float* c) {
    size_t i = blockIdx.x * blockDim.x + threadIdx.x;
    if (i < kN) c[i] = a[i] + b[i];
}

int main() {
    float *hA = (float*)std::malloc(kN * sizeof(float));
    float *hB = (float*)std::malloc(kN * sizeof(float));
    float *hC = (float*)std::malloc(kN * sizeof(float));
    if (!hA || !hB || !hC) {
        std::fprintf(stderr, "gpu-probe: out of memory\n");
        return 2;
    }
    for (size_t i = 0; i < kN; i++) {
        hA[i] = 1.0f;
        hB[i] = 2.0f;
    }
    float *dA, *dB, *dC;
    if (hipMalloc(&dA, kN * sizeof(float)) != hipSuccess) {
        std::fprintf(stderr, "gpu-probe: hipMalloc failed (no GPU?)\n");
        return 3;
    }
    hipMalloc(&dB, kN * sizeof(float));
    hipMalloc(&dC, kN * sizeof(float));
    hipMemcpy(dA, hA, kN * sizeof(float), hipMemcpyHostToDevice);
    hipMemcpy(dB, hB, kN * sizeof(float), hipMemcpyHostToDevice);
    vector_add<<<(kN + 255) / 256, 256>>>(dA, dB, dC);
    hipMemcpy(hC, dC, kN * sizeof(float), hipMemcpyDeviceToHost);
    double sum = 0.0;
    for (size_t i = 0; i < kN; i++) {
        if (hC[i] != 3.0f) {
            std::fprintf(stderr, "gpu-probe: wrong result at %zu: %f\n", i, hC[i]);
            return 4;
        }
        sum += hC[i];
    }
    std::printf("gpu-probe: ok (checksum %.1f, N=%zu)\n", sum, kN);
    return 0;
}
