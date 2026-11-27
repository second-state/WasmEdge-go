// SPDX-License-Identifier: Apache-2.0
#include "shims.h"

#ifdef _WIN32
#include <windows.h>
#else
#include <dlfcn.h>
#endif

const uint8_t *wasmedgego_EmbeddedWasm(const char *path, uint32_t *size,
                                       void **library) {
  // WasmEdge keeps the library that it parsed loaded while the AST module
  // uses its code. Borrow that image. Do not load the path a second time.
#ifdef _WIN32
  HMODULE handle;
  if (!GetModuleHandleExA(0, path, &handle)) {
    return NULL;
  }
  const uint32_t *wasmSize =
      (const uint32_t *)GetProcAddress(handle, "wasm.size");
  const uint8_t *wasm = (const uint8_t *)GetProcAddress(handle, "wasm.code");
#else
  void *handle = dlopen(path, RTLD_LAZY | RTLD_LOCAL | RTLD_NOLOAD);
  if (handle == NULL) {
    return NULL;
  }
  const uint32_t *wasmSize = dlsym(handle, "wasm.size");
  const uint8_t *wasm = dlsym(handle, "wasm.code");
#endif
  if (wasmSize == NULL || wasm == NULL) {
    wasmedgego_ReleaseLibrary(handle);
    return NULL;
  }
  *size = *wasmSize;
  *library = handle;
  return wasm;
}

void wasmedgego_ReleaseLibrary(void *library) {
  if (library != NULL) {
#ifdef _WIN32
    FreeLibrary((HMODULE)library);
#else
    dlclose(library);
#endif
  }
}
