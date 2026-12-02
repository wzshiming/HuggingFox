# HuggingFox CUDA shim, put on PYTHONPATH of every Space container by the hub's Space runner.
#
# Many Spaces call .cuda() or torch.autocast("cuda") unconditionally because huggingface.co runs
# them on NVIDIA GPUs. When the container has no usable CUDA device, this module maps those calls to
# the CPU so the app still starts, slowly. It does nothing when CUDA works (NVIDIA, or AMD through
# ROCm PyTorch, which answers torch.cuda.is_available()), or when HFX_CUDA_SHIM=0.
# Kernels that exist only for CUDA (flash-attn, bitsandbytes' CUDA ops, custom extensions) still fail, and
# so do tensors created directly on CUDA (torch.zeros(..., device="cuda")).

import importlib.abc
import importlib.util
import os
import sys

_HERE = os.path.dirname(os.path.abspath(__file__))


def _chain_image_sitecustomize():
    """Run the sitecustomize this module shadows, if the image ships one."""
    for entry in sys.path:
        if not entry or os.path.abspath(entry) == _HERE:
            continue
        candidate = os.path.join(entry, "sitecustomize.py")
        if os.path.isfile(candidate):
            spec = importlib.util.spec_from_file_location("_hfx_image_sitecustomize", candidate)
            module = importlib.util.module_from_spec(spec)
            try:
                spec.loader.exec_module(module)
            except Exception as exc:  # the image's own hook failing must not stop the app
                print(f"huggingfox: image sitecustomize failed: {exc!r}", file=sys.stderr)
            return


def _is_cuda(torch, device):
    if isinstance(device, bool):
        return False
    if isinstance(device, int):  # .to(0) / .cuda(0): a GPU index
        return True
    if isinstance(device, torch.device):
        return device.type == "cuda"
    if isinstance(device, str):
        return device == "cuda" or device.startswith("cuda:")
    return False


def _patch(torch):
    if os.environ.get("HFX_CUDA_SHIM", "1") == "0":
        return
    try:
        if torch.cuda.is_available():
            return
    except Exception:
        pass
    print("huggingfox: CUDA unavailable, running CUDA calls on CPU", file=sys.stderr, flush=True)

    def to_cpu_args(args, kwargs):
        if "device" in kwargs and _is_cuda(torch, kwargs["device"]):
            kwargs["device"] = "cpu"
        if args and _is_cuda(torch, args[0]):
            args = ("cpu",) + tuple(args[1:])
        return args, kwargs

    # Every replacement is its own function object: torch._dynamo indexes torch's functions by identity
    # and rejects one object standing for several of them.
    def stay():
        def method(self, *args, **kwargs):
            return self

        return method

    torch.Tensor.cuda = stay()
    torch.nn.Module.cuda = stay()
    torch.Tensor.pin_memory = stay()

    for owner in (torch.Tensor, torch.nn.Module):
        original_to = owner.to

        def to(self, *args, _original=original_to, **kwargs):
            args, kwargs = to_cpu_args(args, kwargs)
            return _original(self, *args, **kwargs)

        owner.to = to

    # Tensor factories (torch.zeros(..., device="cuda")) are left alone: wrapping them, or rerouting their
    # device with a TorchFunctionMode, breaks `with torch.device("meta")`, which transformers builds models under.

    original_load = torch.load

    def load(*args, **kwargs):
        # Checkpoints saved from GPUs hold CUDA tensors; on CPU they load only with a map_location.
        kwargs.setdefault("map_location", "cpu")
        return original_load(*args, **kwargs)

    torch.load = load

    Autocast = torch.autocast

    class autocast(Autocast):
        def __init__(self, device_type, dtype=None, enabled=True, cache_enabled=None):
            if device_type == "cuda":
                device_type = "cpu"
                if dtype is None or dtype == torch.float16:
                    dtype = torch.bfloat16  # CPU autocast runs bfloat16
            super().__init__(device_type, dtype=dtype, enabled=enabled, cache_enabled=cache_enabled)

    torch.autocast = autocast
    try:
        torch.amp.autocast = autocast
    except AttributeError:
        pass
    try:
        torch.cuda.amp.autocast = lambda enabled=True, dtype=None, cache_enabled=True: autocast(
            "cuda", dtype=dtype, enabled=enabled, cache_enabled=cache_enabled
        )
    except AttributeError:
        pass

    def noop():
        def function(*args, **kwargs):
            return None

        return function

    for name in ("synchronize", "empty_cache", "set_device", "manual_seed", "manual_seed_all",
                 "reset_peak_memory_stats", "ipc_collect", "init"):
        if hasattr(torch.cuda, name):
            setattr(torch.cuda, name, noop())


class _TorchHook(importlib.abc.MetaPathFinder):
    """Patches torch right after it is first imported, so apps that never import torch pay nothing."""

    def find_spec(self, name, path, target=None):
        if name != "torch":
            return None
        sys.meta_path.remove(self)
        spec = importlib.util.find_spec("torch")
        if spec is None or spec.loader is None:
            return spec
        execute = spec.loader.exec_module

        def exec_module(module):
            execute(module)
            try:
                _patch(module)
            except Exception as exc:
                print(f"huggingfox: CUDA shim failed: {exc!r}", file=sys.stderr)

        spec.loader.exec_module = exec_module
        return spec


if os.environ.get("HFX_CUDA_SHIM", "1") != "0":
    if "torch" in sys.modules:
        _patch(sys.modules["torch"])
    else:
        sys.meta_path.insert(0, _TorchHook())

_chain_image_sitecustomize()
