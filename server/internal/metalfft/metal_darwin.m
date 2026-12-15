//go:build darwin && cgo && metal

#import <Foundation/Foundation.h>
#import <Metal/Metal.h>

typedef struct {
    id<MTLCommandQueue> queue;
    id<MTLComputePipelineState> start, stage, reduce;
    id<MTLBuffer> input, bins, output;
} GPU;
static GPU pool[2];

static id<MTLComputePipelineState> pipeline(id<MTLDevice> device, id<MTLLibrary> lib, NSString *name) {
    id<MTLFunction> f=[lib newFunctionWithName:name];
    if (!f) return nil;
    id<MTLComputePipelineState> p=[device newComputePipelineStateWithFunction:f error:NULL];
    [f release];
    return p;
}

int setupFFT(const char *source) {
    @autoreleasepool {
        int count=0;
        NSArray *devices=MTLCopyAllDevices();
        for (id<MTLDevice> d in devices) {
            NSError *err=nil;
            id<MTLLibrary> lib=[d newLibraryWithSource:[NSString stringWithUTF8String:source] options:nil error:&err];
            if (!lib) { NSLog(@"GP-SDR Metal: %@", err); continue; }
            GPU g={ [d newCommandQueue], pipeline(d,lib,@"startFFT"),pipeline(d,lib,@"stageFFT"),pipeline(d,lib,@"peaks") };
            [lib release];
            if (!g.queue || g.start.maxTotalThreadsPerThreadgroup<256 ||
                g.stage.maxTotalThreadsPerThreadgroup<256 || g.reduce.maxTotalThreadsPerThreadgroup<256) {
                [g.queue release];[g.start release];[g.stage release];[g.reduce release];continue;
            }
            pool[count++]=g;
            NSLog(@"GP-SDR FFT ready on %@", d.name);
            if (count==2) break;
        }
        [devices release];
        return count;
    }
}

static BOOL reserve(id<MTLDevice> device,id<MTLBuffer> *buf, NSUInteger size, MTLResourceOptions opts){
    if ((*buf).length >= size) return YES;
    [*buf release];
    *buf=[device newBufferWithLength:size options:opts];
    return *buf!=nil;
}
static void dispatchFFT(id<MTLComputeCommandEncoder> e, NSUInteger groups) {
    [e dispatchThreadgroups:MTLSizeMake(groups,1,1) threadsPerThreadgroup:MTLSizeMake(256,1,1)];
    [e endEncoding];
}
int runFFT(int index, const void *data, unsigned count, float *out) {
    @autoreleasepool {
        GPU *g=&pool[index];
        unsigned frames=1+(count-16384+8191)/8192;
        id<MTLDevice> device=g->queue.device;
        if (!reserve(device,&g->input,count*2,MTLResourceStorageModeShared) ||
            !reserve(device,&g->bins,frames*16384*8,MTLResourceStorageModePrivate) ||
            !reserve(device,&g->output,16384*4,MTLResourceStorageModeShared)) return 0;
        memcpy(g->input.contents,data,count*2);
        id<MTLCommandBuffer> cmd=[g->queue commandBuffer];
        id<MTLComputeCommandEncoder> e=[cmd computeCommandEncoder];
        if (!e) return 0;
        [e setComputePipelineState:g->start];
        [e setBuffer:g->input offset:0 atIndex:0];
        [e setBuffer:g->bins offset:0 atIndex:1];
        [e setBytes:&count length:4 atIndex:2];
        dispatchFFT(e,frames*32);
        for(unsigned stride=512;stride<16384;stride*=2) {
            e=[cmd computeCommandEncoder];
            if (!e) return 0;
            [e setComputePipelineState:g->stage];
            [e setBuffer:g->bins offset:0 atIndex:0];
            [e setBytes:&stride length:4 atIndex:1];
            dispatchFFT(e,frames*32);
        }
        e=[cmd computeCommandEncoder];
        if (!e) return 0;
        [e setComputePipelineState:g->reduce];
        [e setBuffer:g->bins offset:0 atIndex:0];
        [e setBuffer:g->output offset:0 atIndex:1];
        [e setBytes:&frames length:4 atIndex:2];
        dispatchFFT(e,64);
        [cmd commit];
        [cmd waitUntilCompleted];
        if(cmd.status!=MTLCommandBufferStatusCompleted) return 0;
        memcpy(out,g->output.contents,16384*4);
        return 1;
    }
}
