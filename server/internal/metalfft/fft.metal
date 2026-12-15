#include <metal_stdlib>
using namespace metal;
constant uint N = 16384;
inline void butterfly(thread float2 &a, thread float2 &b, uint index, uint stride) {
    float angle = -M_PI_F * float(index) / float(stride);
    float2 w = float2(cos(angle), sin(angle));
    float2 r = b.x * w + b.y * float2(-w.y, w.x);
    b = a - r;
    a += r;
}
// Start each transform at a half-window hop, shifting the last frame
// back onto the sample buffer just like the CPU implementation.
kernel void startFFT(device const char2 *iq [[buffer(0)]], device float2 *bins [[buffer(1)]],
                     constant uint &count [[buffer(2)]], uint g [[threadgroup_position_in_grid]],
                     uint t [[thread_index_in_threadgroup]]) {
    threadgroup float2 tile[512];
    uint base = g * 512;
    uint offset = min((base / N) * (N / 2), count - N);
    for (uint i=t; i<512; i+=256) {
        uint j = reverse_bits((base+i) % N) >> 18;
        float hann = 0.5f - 0.5f*cos(2*M_PI_F*float(j)/float(N-1));
        tile[i] = float2(iq[offset+j]) * (hann / 128.0f);
    }
    threadgroup_barrier(mem_flags::mem_threadgroup);
    for (uint stride=1; stride<512; stride*=2) {
        uint j=t%stride, i=2*t-j;
        float2 a=tile[i], b=tile[i+stride];
        butterfly(a,b,j,stride);
        tile[i]=a;
        tile[i+stride]=b;
        threadgroup_barrier(mem_flags::mem_threadgroup);
    }
    bins[base+t]=tile[t];
    bins[base+t+256]=tile[t+256];
}
kernel void stageFFT(device float2 *bins [[buffer(0)]], constant uint &stride [[buffer(1)]],
                     uint t [[thread_position_in_grid]]) {
    uint j=t%stride, i=2*t-j;
    float2 a=bins[i], b=bins[i+stride];
    butterfly(a,b,j,stride);
    bins[i]=a;
    bins[i+stride]=b;
}
kernel void peaks(device const float2 *bins [[buffer(0)]], device float *out [[buffer(1)]],
                  constant uint &frames [[buffer(2)]], uint t [[thread_position_in_grid]]) {
    float p=0;
    for (uint i=0;i<frames;i++) {
        float2 x=bins[t+i*N];
        p=max(p,dot(x,x));
    }
    out[t]=p/float(N*N);
}
