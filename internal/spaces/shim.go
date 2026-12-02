package spaces

import _ "embed"

// cudaShim maps CUDA calls to the CPU in Space containers without a usable GPU; see shim/sitecustomize.py.
//
//go:embed shim/sitecustomize.py
var cudaShim []byte

// shimDir holds the shim inside a Space container; it leads PYTHONPATH so Python loads it at startup.
const shimDir = toolsDir + "/python"
