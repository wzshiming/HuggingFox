# HuggingFox shim, put on PYTHONPATH of every Space by the hub's Space runner. It patches libraries right
# after they are first imported, so Spaces written for huggingface.co's GPUs also start on this computer.
#
# CUDA: many Spaces use CUDA unconditionally. When there is no usable CUDA device, those calls go to
# another one: HFX_CUDA_TARGET names it, "cpu" (default) or "mps" (Apple GPUs); "auto" picks mps when
# PyTorch can use it. This does nothing when CUDA works (NVIDIA, or AMD through ROCm PyTorch, which answers
# torch.cuda.is_available()), or when HFX_CUDA_SHIM=0. torch.cuda.is_available() keeps answering False.
# Kernels that exist only for CUDA (custom extensions, bitsandbytes' CUDA ops) still fail.
#
# Memory: with HFX_LOW_MEMORY=1, and always on mps, models loaded without a dtype keep their checkpoint's
# instead of growing to float32.
#
# Ports: apps that hard-code their port are moved to $PORT, where the hub looks for them.

import functools
import importlib.abc
import importlib.util
import inspect
import os
import sys
import time
import types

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


def _target(torch):
    want = os.environ.get("HFX_CUDA_TARGET", "cpu")
    if want in ("auto", "mps"):
        try:
            if torch.backends.mps.is_available():
                return "mps"
        except Exception:
            pass
        return "cpu"
    return "cpu"


# Where CUDA calls go, once torch is patched; None while CUDA is left alone.
_cuda_target = None

# Whether float16 is replaced by bfloat16: the CPU runs float16 models only since PyTorch 2.2.
_no_half = False


def _dtype(torch, dtype):
    return torch.bfloat16 if _no_half and dtype == torch.float16 else dtype


def _patch(torch):
    global _cuda_target, _no_half
    if os.environ.get("HFX_CUDA_SHIM", "1") == "0":
        return
    try:
        if torch.cuda.is_available():
            return
    except Exception:
        pass
    target = _cuda_target = _target(torch)
    print(f"huggingfox: CUDA unavailable, running CUDA calls on {target}", file=sys.stderr, flush=True)

    if target == "cpu":
        try:
            layer = torch.nn.LayerNorm(1, dtype=torch.float16)
            layer(torch.ones(1, 1, dtype=torch.float16)) @ torch.ones(1, 1, dtype=torch.float16)
        except (RuntimeError, TypeError):
            _no_half = True

    def to_target_args(args, kwargs):
        if "device" in kwargs and _is_cuda(torch, kwargs["device"]):
            kwargs["device"] = target
        if _no_half:
            args = tuple(torch.bfloat16 if a is torch.float16 else a for a in args)
            if kwargs.get("dtype") is torch.float16:
                kwargs["dtype"] = torch.bfloat16
        if args and _is_cuda(torch, args[0]):
            args = (target,) + tuple(args[1:])
        return args, kwargs

    # Every replacement is its own function object: torch._dynamo indexes torch's functions by identity
    # and rejects one object standing for several of them.
    def stay():
        def method(self, *args, **kwargs):
            return self

        return method

    def move():
        def method(self, *args, **kwargs):
            return self.to(target)

        return method

    def half():
        def method(self, *args, **kwargs):
            return self.bfloat16()

        return method

    if target == "cpu":
        torch.Tensor.cuda = stay()
        torch.nn.Module.cuda = stay()
    else:
        torch.Tensor.cuda = move()
        torch.nn.Module.cuda = move()
    torch.Tensor.pin_memory = stay()

    for owner in (torch.Tensor, torch.nn.Module):
        original_to = owner.to

        def to(self, *args, _original=original_to, **kwargs):
            args, kwargs = to_target_args(args, kwargs)
            return _original(self, *args, **kwargs)

        owner.to = to
        if _no_half:
            owner.half = half()

    # NumPy has no bfloat16, and code written for float16 converts without a cast.
    original_numpy = torch.Tensor.numpy

    @functools.wraps(original_numpy)
    def numpy(self, *args, **kwargs):
        return original_numpy(self.float() if self.dtype == torch.bfloat16 else self, *args, **kwargs)

    torch.Tensor.numpy = numpy

    _patch_factories(torch, target)
    _patch_generator(torch, target)

    original_load = torch.load

    # Checkpoints saved from GPUs hold CUDA tensors; without CUDA they load only with a map_location.
    @functools.wraps(original_load)
    def load(f, map_location=None, *args, **kwargs):
        if map_location is None or _is_cuda(torch, map_location):
            map_location = target
        elif isinstance(map_location, dict):
            map_location = {k: target if _is_cuda(torch, v) else v for k, v in map_location.items()}
        return original_load(f, map_location, *args, **kwargs)

    torch.load = load

    Autocast = torch.autocast
    autocast_device = "cpu"
    if target == "mps":
        try:  # MPS autocast arrived in PyTorch 2.5
            with Autocast("mps", dtype=torch.float16):
                pass
            autocast_device = "mps"
        except Exception:
            pass

    class autocast(Autocast):
        def __init__(self, device_type, dtype=None, enabled=True, cache_enabled=None):
            if device_type == "cuda":
                device_type = autocast_device
                if device_type == "cpu" and (dtype is None or dtype == torch.float16):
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


    # What apps ask about the GPU before loading a model; without CUDA these raise.
    def total_memory():
        try:
            return os.sysconf("SC_PAGE_SIZE") * os.sysconf("SC_PHYS_PAGES")
        except (ValueError, OSError):
            return 8 << 30

    def free_memory():
        try:
            return os.sysconf("SC_PAGE_SIZE") * os.sysconf("SC_AVPHYS_PAGES")
        except (ValueError, OSError):  # not on macOS
            return total_memory() // 2

    torch.cuda.mem_get_info = lambda device=None: (free_memory(), total_memory())
    torch.cuda.get_device_name = lambda device=None: target
    torch.cuda.get_device_properties = lambda device=None: types.SimpleNamespace(
        name=target, total_memory=total_memory(), major=0, minor=0, multi_processor_count=1)


def _patch_factories(torch, target):
    """Send torch.zeros(..., device="cuda") and the like to target.

    torch finds these functions by identity in three places, so replacing them takes care: a device context
    (`with torch.device("meta")`, which transformers builds models under) applies to a cached set of
    functions, filled here while they are still the originals; TorchScript has a table of builtins, which
    the replacements join; and pickle looks them up by name.
    """
    try:
        from torch.utils._device import _device_constructors

        _device_constructors()
    except ImportError:  # before PyTorch 2.0, which has no device contexts
        pass
    try:
        from torch.jit import _builtins
    except ImportError:
        _builtins = None

    def replace(owner, name):
        original = getattr(owner, name, None)
        if original is None:
            return

        @functools.wraps(original)
        def factory(*args, **kwargs):
            if "device" in kwargs and _is_cuda(torch, kwargs["device"]):
                kwargs["device"] = target
            if _no_half and kwargs.get("dtype") is torch.float16:
                kwargs["dtype"] = torch.bfloat16
            return original(*args, **kwargs)

        if owner is torch:
            factory.__module__, factory.__qualname__ = "torch", name
            builtin = _builtins and _builtins._find_builtin(original)
            if builtin:
                _builtins._register_builtin(factory, builtin)
        setattr(owner, name, factory)

    for name in ("tensor", "as_tensor", "zeros", "ones", "empty", "full", "eye", "arange", "linspace", "logspace",
                 "rand", "randn", "randint", "randperm", "zeros_like", "ones_like", "empty_like", "full_like",
                 "rand_like", "randn_like", "randint_like"):
        replace(torch, name)
    for name in ("new_tensor", "new_zeros", "new_ones", "new_empty", "new_full"):
        replace(torch.Tensor, name)


def _patch_generator(torch, target):
    original = torch.Generator

    # A CPU generator seeds sampling on every device; diffusers accepts one for mps too.
    class Meta(type(original)):
        def __instancecheck__(cls, instance):
            return isinstance(instance, original)

        def __call__(cls, device="cpu"):
            return original("cpu" if _is_cuda(torch, device) else device)

    try:
        torch.Generator = Meta("Generator", (original,), {"__module__": "torch"})
    except TypeError:  # a build whose Generator cannot be subclassed
        pass


def _torch():
    """The patched torch, or None when CUDA is left alone."""
    return sys.modules.get("torch") if _cuda_target else None


def _on_target(torch, device_map):
    if _is_cuda(torch, device_map):
        return _cuda_target
    if isinstance(device_map, dict):
        return {k: _cuda_target if _is_cuda(torch, v) else v for k, v in device_map.items()}
    return device_map


def _keeps_checkpoint_dtype():
    return _cuda_target == "mps" or os.environ.get("HFX_LOW_MEMORY") == "1"


def _prepare_dtype(torch, kwargs, default):
    """Replace a dtype this device cannot run, and name one where the library would grow to float32."""
    names = [name for name in ("dtype", "torch_dtype") if kwargs.get(name) is not None]
    for name in names:
        kwargs[name] = _dtype(torch, getattr(torch, kwargs[name], kwargs[name]) if isinstance(kwargs[name], str) else kwargs[name])
    if not names and _keeps_checkpoint_dtype():
        kwargs["torch_dtype"] = default


def _wrap_classmethod(cls, name, prepare):
    """Run prepare(kwargs) before a classmethod."""
    original = cls.__dict__[name].__func__

    @functools.wraps(original)
    def method(klass, *args, **kwargs):
        prepare(kwargs)
        return original(klass, *args, **kwargs)

    setattr(cls, name, classmethod(method))


def _drop_flash_attention(kwargs):
    """flash-attn runs on CUDA only; without the request, transformers picks what works here."""
    if str(kwargs.get("attn_implementation") or "").startswith("flash_attention"):
        del kwargs["attn_implementation"]
    kwargs.pop("use_flash_attention_2", None)


def _patch_transformers_models(module):
    if not _torch():
        return

    def prepare(kwargs):
        if kwargs.get("device_map") is not None:
            kwargs["device_map"] = _on_target(_torch(), kwargs["device_map"])
        _drop_flash_attention(kwargs)
        _prepare_dtype(_torch(), kwargs, _torch().bfloat16 if _no_half else "auto")

    _wrap_classmethod(module.PreTrainedModel, "from_pretrained", prepare)


def _patch_transformers_auto(module):
    if _torch():
        for name in ("from_pretrained", "from_config"):
            _wrap_classmethod(module._BaseAutoModelClass, name, _drop_flash_attention)


def _patch_transformers_pipelines(module):
    torch = _torch()
    if not torch:
        return
    original = module.pipeline

    @functools.wraps(original)
    def pipeline(*args, **kwargs):
        if kwargs.get("device") != -1 and _is_cuda(torch, kwargs.get("device")):  # -1 is the CPU
            kwargs["device"] = _cuda_target
        if kwargs.get("device_map") is not None:
            kwargs["device_map"] = _on_target(torch, kwargs["device_map"])
        if isinstance(kwargs.get("model_kwargs"), dict):
            _drop_flash_attention(kwargs["model_kwargs"])
        return original(*args, **kwargs)

    module.pipeline = pipeline


def _patch_diffusers_pipelines(module):
    torch = _torch()
    if not torch:
        return
    Pipeline = module.DiffusionPipeline

    def prepare(kwargs):
        # diffusers takes "cuda" or "balanced" here, never "cpu" or "mps": load normally, then move.
        if _is_cuda(torch, kwargs.get("device_map")):
            del kwargs["device_map"]
        _prepare_dtype(torch, kwargs, torch.float16 if _cuda_target == "mps" else torch.bfloat16)

    _wrap_classmethod(Pipeline, "from_pretrained", prepare)

    # Moving parts between the CPU and the GPU saves nothing where both share memory, or without a GPU.
    def on_target():
        def offload(self, *args, **kwargs):
            self.to(_cuda_target)

        return offload

    for name in ("enable_model_cpu_offload", "enable_sequential_cpu_offload"):
        if hasattr(Pipeline, name):
            setattr(Pipeline, name, on_target())


def _patch_diffusers_models(module):
    torch = _torch()
    if not torch:
        return

    def prepare(kwargs):
        if _is_cuda(torch, kwargs.get("device_map")):
            del kwargs["device_map"]
        _prepare_dtype(torch, kwargs, torch.float16 if _cuda_target == "mps" else torch.bfloat16)

    _wrap_classmethod(module.ModelMixin, "from_pretrained", prepare)


def _patch_spaces(module):
    """Ahead-of-time compilation is a ZeroGPU speed-up built for CUDA: keep the models as they are."""

    if not _torch():
        return
    for name in ("aoti_compile", "aoti_apply", "aoti_patch", "aoti_load", "aoti_blocks_load"):
        if hasattr(module, name):
            setattr(module, name, lambda *args, **kwargs: None)


def _app_port():
    """The port the hub gave this app, 0 when it gave none."""
    try:
        return int(os.environ.get("PORT", "0"))
    except ValueError:
        return 0


def _is_space_port(port):
    """Whether an app names its port as Spaces have it: 7860, or the app_port of its README."""
    return str(port) in ("7860", os.environ.get("HFX_APP_PORT", "7860"))


def _gradio_major():
    try:
        from importlib.metadata import version

        return int(version("gradio").split(".")[0])
    except Exception:
        return 0


def _patch_gradio_blocks(module):
    original = module.Blocks.launch
    launched = []

    @functools.wraps(original)
    def launch(self, *args, **kwargs):
        bound = inspect.signature(original).bind_partial(self, *args, **kwargs).arguments
        extra = bound.pop("kwargs", {})
        if bound.get("share"):
            print("huggingfox: not opening a public gradio.live tunnel (share=True)", file=sys.stderr, flush=True)
            bound["share"] = False
        # Only the first app: a second one needs a port of its own.
        if _app_port() and not launched:
            bound["server_name"], bound["server_port"] = "127.0.0.1", _app_port()
            launched.append(True)
        return original(**bound, **extra)

    module.Blocks.launch = launch


def _without_example_caching(function):
    """Before gradio 5 (which reads GRADIO_CACHE_MODE), cache_examples=True runs the model on every example
    before the app starts, which takes long without a GPU; without it, an example only fills in the inputs."""

    @functools.wraps(function)
    def wrapper(*args, **kwargs):
        if kwargs.get("cache_examples") is True:
            print("huggingfox: not running the examples at startup (cache_examples=True)", file=sys.stderr, flush=True)
            kwargs["cache_examples"] = False
        return function(*args, **kwargs)

    return wrapper


def _patch_gradio_helpers(module):
    if _gradio_major() < 5:
        module.create_examples = _without_example_caching(module.create_examples)


def _patch_gradio_interface(module):
    if _gradio_major() < 5:
        module.Interface.__init__ = _without_example_caching(module.Interface.__init__)


def _patch_gradio_oauth(module):
    """Off huggingface.co, a sign-in button acts as whoever `hf auth login` signed in, and the app does not
    start when nobody did. Give it a local user; its token opens nothing."""
    original = module._get_mocked_oauth_info

    @functools.wraps(original)
    def mocked():
        try:
            return original()
        except Exception:
            now = int(time.time())
            return {
                "access_token": "mock-oauth-token-for-local-dev", "token_type": "bearer", "expires_in": 3600,
                "id_token": "AAAAAAAAAAAAAAAAAAAAAAAAAA", "scope": "openid profile", "expires_at": now + 8 * 3600,
                "userinfo": {
                    "sub": "11111111111111111111111", "name": "Local user", "preferred_username": "local",
                    "profile": "", "picture": "", "website": "", "aud": "00000000-0000-0000-0000-000000000000",
                    "auth_time": now, "nonce": "aaaaaaaaaaaaaaaaaaa", "iat": now, "exp": now + 3600,
                    "iss": "https://huggingface.co",
                },
            }

    module._get_mocked_oauth_info = mocked


def _patch_uvicorn(module):
    original = module.Config.__init__

    @functools.wraps(original)
    def init(self, app, host="127.0.0.1", port=8000, *args, **kwargs):
        if _app_port() and _is_space_port(port):
            host, port = "127.0.0.1", _app_port()
        original(self, app, host, port, *args, **kwargs)

    module.Config.__init__ = init


def _patch_flask(module):
    original = module.Flask.run

    @functools.wraps(original)
    def run(self, host=None, port=None, *args, **kwargs):
        if _app_port() and _is_space_port(port):
            host, port = "127.0.0.1", _app_port()
        return original(self, host, port, *args, **kwargs)

    module.Flask.run = run


_PATCHES = {
    "torch": _patch,
    "transformers.modeling_utils": _patch_transformers_models,
    "transformers.models.auto.auto_factory": _patch_transformers_auto,
    "transformers.pipelines": _patch_transformers_pipelines,
    "diffusers.pipelines.pipeline_utils": _patch_diffusers_pipelines,
    "diffusers.models.modeling_utils": _patch_diffusers_models,
    "spaces": _patch_spaces,
    "gradio.blocks": _patch_gradio_blocks,
    "gradio.helpers": _patch_gradio_helpers,
    "gradio.interface": _patch_gradio_interface,
    "gradio.oauth": _patch_gradio_oauth,
    "uvicorn.config": _patch_uvicorn,
    "flask.app": _patch_flask,
}


class _PatchHook(importlib.abc.MetaPathFinder):
    """Patches a module right after it first runs, so apps pay nothing for libraries they never import.

    Libraries probe for others with importlib.util.find_spec before importing them (transformers does so
    for torch), so finding a module is not importing it: a patch is spent when its module runs.
    """

    def __init__(self):
        self.pending = dict(_PATCHES)

    def find_spec(self, name, path, target=None):
        if name not in self.pending:
            return None
        spec = None
        for finder in sys.meta_path:
            if finder is not self and hasattr(finder, "find_spec"):
                spec = finder.find_spec(name, path, target)
                if spec is not None:
                    break
        if spec is None or not hasattr(spec.loader, "exec_module"):
            return spec
        execute = spec.loader.exec_module

        def exec_module(module):
            execute(module)
            patch = self.pending.pop(name, None)
            if patch:
                try:
                    patch(module)
                except Exception as exc:  # the app may well run without the patch
                    print(f"huggingfox: could not patch {name}: {exc!r}", file=sys.stderr, flush=True)

        spec.loader.exec_module = exec_module
        return spec


sys.meta_path.insert(0, _PatchHook())

_chain_image_sitecustomize()
