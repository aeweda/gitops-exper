# Running the model on a GPU

The lab serves Qwen2.5 0.5B on CPU, and KEDA scales it on CPU use. This page
shows what changes on a cluster with GPU nodes. None of it runs in the lab.

## Why the lab stays on CPU

The lab runs k3d on Docker Desktop under WSL2. Windows shares a GPU with WSL
only through one bridge device, `/dev/dxg`. That causes two problems:

- **Kubernetes sees no GPU.** NVIDIA's and AMD's device plugins look for the
  usual Linux devices (`/dev/nvidia*`, or `/dev/kfd` and `/dev/dri`), so the
  cluster counts zero GPUs.
- **There is no GPU usage to scale on.** On the AMD card this was tested on, no
  GPU utilization reaches Linux, so KEDA would have nothing to read.

A 0.5B model answers at about 70 tokens per second on two CPU cores, so CPU is
enough here.

## The changes for a GPU node

**1. Install the vendor's GPU stack.** Use NVIDIA's GPU Operator or AMD's GPU
Operator; both are certified on OpenShift. Each adds:

- a device plugin, which makes `nvidia.com/gpu` or `amd.com/gpu` requestable;
- a metrics exporter for Prometheus (DCGM exporter on NVIDIA, AMD's device
  metrics exporter on AMD).

Taint the GPU nodes, so that only workloads that need a GPU land there.

**2. Use llama.cpp's GPU image.** In `servingruntime.yaml`, swap the image for
`server-cuda-v1.1.1` or `server-rocm-v1.1.1`, pinned by digest. Then add these
arguments:

```yaml
- --n-gpu-layers
- "999" # every layer on the GPU
```

**3. Ask for a GPU** in the environment's patch for the InferenceService:

```yaml
spec:
  predictor:
    tolerations:
      - key: nvidia.com/gpu
        operator: Exists
        effect: NoSchedule
    model:
      resources:
        limits:
          nvidia.com/gpu: 1 # or amd.com/gpu
```

Each replica then holds a whole GPU, so `maxReplicas` can't exceed the GPUs
available. To share a GPU between pods, use time-slicing in the device plugin,
or MIG on cards that support it. A 24 GB card would serve a 7B to 14B model;
0.5B doesn't need a GPU.

**4. Scale on a Prometheus metric.** KServe passes this to KEDA in the same way
as the CPU metric. Swap the `autoScaling` block:

```yaml
autoScaling:
  metrics:
    - type: External
      external:
        metric:
          backend: prometheus
          serverAddress: http://prometheus.monitoring.svc:9090
          # GPU busy %, averaged over the model's pods (NVIDIA DCGM):
          query: avg(DCGM_FI_DEV_GPU_UTIL{namespace="prod", pod=~"model-predictor-.*"})
        target:
          type: Value
          value: "70"
```

GPU utilization is a weak signal for a language model, though. One long answer
keeps the GPU near 100%, so it reads the same with one user or twenty. The
signal vLLM and KServe recommend is requests in flight. llama.cpp reports it
when started with `--metrics`, as the lab's runtime is:

```yaml
query: avg(llamacpp:requests_processing{namespace="prod"}) # conversations per pod
target:
  type: Value
  value: "2" # the runtime's --parallel
```

Either way, the cluster needs Prometheus scraping the model's pods. The model's
network policy then has to allow Prometheus in on port 8080.
