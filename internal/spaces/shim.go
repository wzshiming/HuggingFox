package spaces

import _ "embed"

// cudaShim maps CUDA calls to MPS or the CPU in Spaces without a usable CUDA GPU; see shim/sitecustomize.py.
//
//go:embed shim/sitecustomize.py
var cudaShim []byte
