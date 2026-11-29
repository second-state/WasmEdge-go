// SPDX-License-Identifier: Apache-2.0
#ifndef WASMEDGE_GO_SHIMS_H
#define WASMEDGE_GO_SHIMS_H

#include <stdint.h>
#include <stdbool.h>
#include <stdlib.h>
#include <string.h>

// The official Windows SDK uses the MSVC two-word representation even when
// cgo compiles this translation unit with MinGW. Match the DLL's public ABI.
#ifdef _WIN32
#define WASMEDGE_C_API_INT128_H
typedef struct uint128_t {
  uint64_t Low, High;
} uint128_t;
typedef struct int128_t {
  uint64_t Low;
  int64_t High;
} int128_t;
#endif
#include <wasmedge/wasmedge.h>

#ifdef _WIN64
_Static_assert(sizeof(WasmEdge_Value) == 24 && _Alignof(WasmEdge_Value) == 8,
               "WasmEdge_Value must match the Windows DLL ABI");
#endif

// shims.c implements this gateway from host functions to a Go export.
WasmEdge_Result wasmedgego_HostFuncInvoke(
    void *This, void *Data, const WasmEdge_CallingFrameContext *CallFrameCxt,
    const WasmEdge_Value *Params, const uint32_t ParamLen,
    WasmEdge_Value *Returns, const uint32_t ReturnLen);

// shims.c implements this gateway from module host-data finalizers to a Go
// export.
void wasmedgego_ModuleHostDataFinalizer(void *Data);

// shims.c implements this gateway from the logging callback to a Go export.
void wasmedgego_LogCallback(const WasmEdge_LogMessage *Message);

// wasmedgego_EmbeddedWasm returns the WebAssembly binary that the AOT compiler
// of WasmEdge embeds in a native library at path. It does this only if the
// process already loaded the library. Otherwise, it returns NULL. The binary
// stays valid until the caller calls wasmedgego_ReleaseLibrary(*library).
// aotlib.c implements both functions.
const uint8_t *wasmedgego_EmbeddedWasm(const char *path, uint32_t *size,
                                       void **library);
void wasmedgego_ReleaseLibrary(void *library);

// signals.c implements these functions for the signal handlers around
// compilations.
void wasmedgego_AdoptFaultHandlers(bool keepDefault);
void wasmedgego_SaveCompileHandlers(void);
void wasmedgego_RestoreCompileHandlers(bool faults);
void wasmedgego_RestoreNativeFaultHandlers(void);
void wasmedgego_FlushStdout(void);

bool wasmedgego_InAnyExecutorCallback(void);
uint32_t wasmedgego_CallbackExecutors(const WasmEdge_ExecutorContext **out,
                                      uint32_t len);
void wasmedgego_SetInLogCallback(bool in);
bool wasmedgego_InLogCallback(void);
WasmEdge_Result wasmedgego_ExecutorInvokeFor(
    WasmEdge_ExecutorContext *executor,
    const WasmEdge_FunctionInstanceContext *fn, const WasmEdge_Value *params,
    uint32_t param_len, WasmEdge_Value *returns, uint32_t return_len,
    const WasmEdge_ExecutorContext *owner);
bool wasmedgego_InExecutorCallback(const WasmEdge_ExecutorContext *executor);
WasmEdge_FunctionInstanceContext *wasmedgego_NewCancellationProbe(void);
void wasmedgego_DrainCancellation(
    WasmEdge_ExecutorContext *executor,
    const WasmEdge_FunctionInstanceContext *probe);
bool wasmedgego_WASIResolveFd(int32_t fd, bool custom, uint64_t *handler);
void wasmedgego_SaveFaultHandlers(void);
void wasmedgego_RestoreFaultHandlers(void);
bool wasmedgego_PrepareFaultRouting(void);
bool wasmedgego_InstallFaultRouter(void);
bool wasmedgego_EnsureFaultRouter(void);
void wasmedgego_ForgetFaultRouter(void);
void wasmedgego_SetParksFaultRouter(bool parks);
bool wasmedgego_ParksFaultRouter(void);

// shims.c implements these gateways from the hooks before and after host
// functions to Go exports.
void wasmedgego_PreHostFuncHook(void *Data);
void wasmedgego_PostHostFuncHook(void *Data);

static inline WasmEdge_FunctionInstanceContext *
wasmedgego_FunctionInstanceCreateBinding(const WasmEdge_FunctionTypeContext *t,
                                         uintptr_t id, uint64_t cost) {
  return WasmEdge_FunctionInstanceCreateBinding(
      t, wasmedgego_HostFuncInvoke, (void *)id, NULL, cost);
}

static inline WasmEdge_ModuleInstanceContext *
wasmedgego_ModuleInstanceCreateWithData(const char *name, uint32_t name_len,
                                        uintptr_t data_id) {
  return WasmEdge_ModuleInstanceCreateWithData(
      WasmEdge_StringWrap(name, name_len), (void *)data_id,
      wasmedgego_ModuleHostDataFinalizer);
}

static inline uintptr_t
wasmedgego_ModuleInstanceGetHostData(const WasmEdge_ModuleInstanceContext *cxt) {
  return (uintptr_t)WasmEdge_ModuleInstanceGetHostData(cxt);
}

static inline void wasmedgego_LogEnableCallback(void) {
  WasmEdge_LogSetCallback(wasmedgego_LogCallback);
}

static inline void wasmedgego_RegisterPreHostHook(WasmEdge_ExecutorContext *cxt,
                                                  uintptr_t hook_id) {
  if (hook_id == 0) {
    WasmEdge_ExecutorExperimentalRegisterPreHostFunction(cxt, NULL, NULL);
  } else {
    WasmEdge_ExecutorExperimentalRegisterPreHostFunction(
        cxt, (void *)hook_id, wasmedgego_PreHostFuncHook);
  }
}

static inline void
wasmedgego_RegisterPostHostHook(WasmEdge_ExecutorContext *cxt,
                                uintptr_t hook_id) {
  if (hook_id == 0) {
    WasmEdge_ExecutorExperimentalRegisterPostHostFunction(cxt, NULL, NULL);
  } else {
    WasmEdge_ExecutorExperimentalRegisterPostHostFunction(
        cxt, (void *)hook_id, wasmedgego_PostHostFuncHook);
  }
}

// These V128 helpers are portable. They work with each representation of
// int128_t and do not depend on the byte order.
static inline WasmEdge_Value wasmedgego_ValueGenV128(uint64_t low,
                                                     uint64_t high) {
#if !defined(_WIN32) && (defined(__x86_64__) || defined(__aarch64__) ||         \
    (defined(__riscv) && __riscv_xlen == 64) || defined(__s390x__))
  uint128_t u = (((uint128_t)high) << 64) | (uint128_t)low;
  return WasmEdge_ValueGenV128((int128_t)u);
#else
  int128_t val;
  val.Low = low;
  val.High = high;
  return WasmEdge_ValueGenV128(val);
#endif
}

static inline void wasmedgego_ValueGetV128(WasmEdge_Value v, uint64_t *low,
                                           uint64_t *high) {
  int128_t val = WasmEdge_ValueGetV128(v);
#if !defined(_WIN32) && (defined(__x86_64__) || defined(__aarch64__) ||         \
    (defined(__riscv) && __riscv_xlen == 64) || defined(__s390x__))
  uint128_t u = (uint128_t)val;
  *low = (uint64_t)u;
  *high = (uint64_t)(u >> 64);
#else
  *low = val.Low;
  *high = val.High;
#endif
}

// These ExternRef helpers cast between integer slot IDs and pointers on the C
// side. Thus, Go never creates an unsafe.Pointer from a value that is not a
// pointer.
static inline WasmEdge_Value wasmedgego_ValueGenExternRef(uintptr_t id) {
  return WasmEdge_ValueGenExternRef((void *)id);
}

static inline uintptr_t wasmedgego_ValueGetExternRef(WasmEdge_Value v) {
  return (uintptr_t)WasmEdge_ValueGetExternRef(v);
}

// These wrappers construct WasmEdge_String and WasmEdge_Bytes values on the C
// stack and copy no data.
static inline WasmEdge_ModuleInstanceContext *
wasmedgego_ModuleInstanceCreate(const char *name, uint32_t name_len) {
  return WasmEdge_ModuleInstanceCreate(WasmEdge_StringWrap(name, name_len));
}

static inline WasmEdge_Result
wasmedgego_ModuleInstanceAddFunction(WasmEdge_ModuleInstanceContext *cxt,
                                     const char *name, uint32_t name_len,
                                     WasmEdge_FunctionInstanceContext *fn) {
  return WasmEdge_ModuleInstanceAddFunction(
      cxt, WasmEdge_StringWrap(name, name_len), fn);
}

static inline WasmEdge_Result
wasmedgego_ModuleInstanceAddTable(WasmEdge_ModuleInstanceContext *cxt,
                                  const char *name, uint32_t name_len,
                                  WasmEdge_TableInstanceContext *tbl) {
  return WasmEdge_ModuleInstanceAddTable(
      cxt, WasmEdge_StringWrap(name, name_len), tbl);
}

static inline WasmEdge_Result
wasmedgego_ModuleInstanceAddMemory(WasmEdge_ModuleInstanceContext *cxt,
                                   const char *name, uint32_t name_len,
                                   WasmEdge_MemoryInstanceContext *mem) {
  return WasmEdge_ModuleInstanceAddMemory(
      cxt, WasmEdge_StringWrap(name, name_len), mem);
}

static inline WasmEdge_Result
wasmedgego_ModuleInstanceAddGlobal(WasmEdge_ModuleInstanceContext *cxt,
                                   const char *name, uint32_t name_len,
                                   WasmEdge_GlobalInstanceContext *glob) {
  return WasmEdge_ModuleInstanceAddGlobal(
      cxt, WasmEdge_StringWrap(name, name_len), glob);
}

static inline WasmEdge_FunctionInstanceContext *
wasmedgego_ModuleInstanceFindFunction(const WasmEdge_ModuleInstanceContext *cxt,
                                      const char *name, uint32_t name_len) {
  return WasmEdge_ModuleInstanceFindFunction(
      cxt, WasmEdge_StringWrap(name, name_len));
}

static inline WasmEdge_TableInstanceContext *
wasmedgego_ModuleInstanceFindTable(const WasmEdge_ModuleInstanceContext *cxt,
                                   const char *name, uint32_t name_len) {
  return WasmEdge_ModuleInstanceFindTable(
      cxt, WasmEdge_StringWrap(name, name_len));
}

static inline WasmEdge_MemoryInstanceContext *
wasmedgego_ModuleInstanceFindMemory(const WasmEdge_ModuleInstanceContext *cxt,
                                    const char *name, uint32_t name_len) {
  return WasmEdge_ModuleInstanceFindMemory(
      cxt, WasmEdge_StringWrap(name, name_len));
}

static inline WasmEdge_TagInstanceContext *
wasmedgego_ModuleInstanceFindTag(const WasmEdge_ModuleInstanceContext *cxt,
                                 const char *name, uint32_t name_len) {
  return WasmEdge_ModuleInstanceFindTag(
      cxt, WasmEdge_StringWrap(name, name_len));
}

static inline WasmEdge_GlobalInstanceContext *
wasmedgego_ModuleInstanceFindGlobal(const WasmEdge_ModuleInstanceContext *cxt,
                                    const char *name, uint32_t name_len) {
  return WasmEdge_ModuleInstanceFindGlobal(
      cxt, WasmEdge_StringWrap(name, name_len));
}

static inline WasmEdge_Result
wasmedgego_LoaderParseFromBytes(WasmEdge_LoaderContext *cxt,
                                WasmEdge_ASTModuleContext **out,
                                const uint8_t *buf, uint32_t len) {
  return WasmEdge_LoaderParseFromBytes(cxt, out, WasmEdge_BytesWrap(buf, len));
}

static inline WasmEdge_Result
wasmedgego_CompilerCompileFromBytes(WasmEdge_CompilerContext *cxt,
                                    const uint8_t *buf, uint32_t len,
                                    const char *out_path) {
  return WasmEdge_CompilerCompileFromBytes(cxt, WasmEdge_BytesWrap(buf, len),
                                           out_path);
}

static inline const WasmEdge_ModuleInstanceContext *
wasmedgego_StoreFindModule(const WasmEdge_StoreContext *cxt, const char *name,
                           uint32_t name_len) {
  return WasmEdge_StoreFindModule(cxt, WasmEdge_StringWrap(name, name_len));
}

// wasmedgego_InstantiationFrame is an entry in the list of the stores that a
// thread instantiates modules in, innermost first. A start function can
// instantiate more modules in them through host callbacks on the same thread.
typedef struct wasmedgego_InstantiationFrame {
  const WasmEdge_StoreContext *store;
  const struct wasmedgego_InstantiationFrame *prev;
} wasmedgego_InstantiationFrame;
void wasmedgego_PushInstantiation(wasmedgego_InstantiationFrame *frame,
                                  const WasmEdge_StoreContext *store);
void wasmedgego_PopInstantiation(const wasmedgego_InstantiationFrame *frame);
bool wasmedgego_InstantiatesInto(const WasmEdge_StoreContext *store);

static inline WasmEdge_Result wasmedgego_ExecutorInstantiate(
    WasmEdge_ExecutorContext *cxt, WasmEdge_ModuleInstanceContext **out,
    WasmEdge_StoreContext *store, const WasmEdge_ASTModuleContext *ast) {
  wasmedgego_InstantiationFrame frame;
  wasmedgego_PushInstantiation(&frame, store);
  WasmEdge_Result res = WasmEdge_ExecutorInstantiate(cxt, out, store, ast);
  wasmedgego_PopInstantiation(&frame);
  return res;
}

static inline WasmEdge_Result wasmedgego_ExecutorRegister(
    WasmEdge_ExecutorContext *cxt, WasmEdge_ModuleInstanceContext **out,
    WasmEdge_StoreContext *store, const WasmEdge_ASTModuleContext *ast,
    const char *name, uint32_t name_len) {
  wasmedgego_InstantiationFrame frame;
  wasmedgego_PushInstantiation(&frame, store);
  WasmEdge_Result res = WasmEdge_ExecutorRegister(
      cxt, out, store, ast, WasmEdge_StringWrap(name, name_len));
  wasmedgego_PopInstantiation(&frame);
  return res;
}

static inline WasmEdge_Result wasmedgego_ExecutorRegisterImportWithAlias(
    WasmEdge_ExecutorContext *cxt, WasmEdge_StoreContext *store,
    const WasmEdge_ModuleInstanceContext *imp, const char *alias,
    uint32_t alias_len) {
  return WasmEdge_ExecutorRegisterImportWithAlias(
      cxt, store, imp, WasmEdge_StringWrap(alias, alias_len));
}

static inline WasmEdge_Result
wasmedgego_VMRegisterModuleFromFile(WasmEdge_VMContext *cxt, const char *name,
                                    uint32_t name_len, const char *path) {
  wasmedgego_InstantiationFrame frame;
  wasmedgego_PushInstantiation(&frame, WasmEdge_VMGetStoreContext(cxt));
  WasmEdge_Result res = WasmEdge_VMRegisterModuleFromFile(
      cxt, WasmEdge_StringWrap(name, name_len), path);
  wasmedgego_PopInstantiation(&frame);
  return res;
}

static inline WasmEdge_Result wasmedgego_VMRegisterModuleFromBytes(
    WasmEdge_VMContext *cxt, const char *name, uint32_t name_len,
    const uint8_t *buf, uint32_t buf_len) {
  wasmedgego_InstantiationFrame frame;
  wasmedgego_PushInstantiation(&frame, WasmEdge_VMGetStoreContext(cxt));
  WasmEdge_Result res = WasmEdge_VMRegisterModuleFromBytes(
      cxt, WasmEdge_StringWrap(name, name_len),
      WasmEdge_BytesWrap(buf, buf_len));
  wasmedgego_PopInstantiation(&frame);
  return res;
}

static inline WasmEdge_Result wasmedgego_VMRegisterModuleFromASTModule(
    WasmEdge_VMContext *cxt, const char *name, uint32_t name_len,
    const WasmEdge_ASTModuleContext *ast) {
  wasmedgego_InstantiationFrame frame;
  wasmedgego_PushInstantiation(&frame, WasmEdge_VMGetStoreContext(cxt));
  WasmEdge_Result res = WasmEdge_VMRegisterModuleFromASTModule(
      cxt, WasmEdge_StringWrap(name, name_len), ast);
  wasmedgego_PopInstantiation(&frame);
  return res;
}

static inline WasmEdge_Result
wasmedgego_VMInstantiate(WasmEdge_VMContext *cxt) {
  wasmedgego_InstantiationFrame frame;
  wasmedgego_PushInstantiation(&frame, WasmEdge_VMGetStoreContext(cxt));
  WasmEdge_Result res = WasmEdge_VMInstantiate(cxt);
  wasmedgego_PopInstantiation(&frame);
  return res;
}

static inline WasmEdge_Result wasmedgego_VMRegisterModuleFromImportWithAlias(
    WasmEdge_VMContext *cxt, const char *alias, uint32_t alias_len,
    const WasmEdge_ModuleInstanceContext *imp) {
  return WasmEdge_VMRegisterModuleFromImportWithAlias(
      cxt, WasmEdge_StringWrap(alias, alias_len), imp);
}

static inline WasmEdge_Result
wasmedgego_VMLoadWasmFromBytes(WasmEdge_VMContext *cxt, const uint8_t *buf,
                               uint32_t buf_len) {
  return WasmEdge_VMLoadWasmFromBytes(cxt, WasmEdge_BytesWrap(buf, buf_len));
}

static inline WasmEdge_Result
wasmedgego_VMExecute(WasmEdge_VMContext *cxt, const char *fn, uint32_t fn_len,
                     const WasmEdge_Value *params, uint32_t param_len,
                     WasmEdge_Value *returns, uint32_t return_len) {
  return WasmEdge_VMExecute(cxt, WasmEdge_StringWrap(fn, fn_len), params,
                            param_len, returns, return_len);
}

static inline WasmEdge_Result wasmedgego_VMExecuteRegistered(
    WasmEdge_VMContext *cxt, const char *mod, uint32_t mod_len, const char *fn,
    uint32_t fn_len, const WasmEdge_Value *params, uint32_t param_len,
    WasmEdge_Value *returns, uint32_t return_len) {
  return WasmEdge_VMExecuteRegistered(
      cxt, WasmEdge_StringWrap(mod, mod_len), WasmEdge_StringWrap(fn, fn_len),
      params, param_len, returns, return_len);
}

static inline WasmEdge_Async *
wasmedgego_VMAsyncExecute(WasmEdge_VMContext *cxt, const char *fn,
                          uint32_t fn_len, const WasmEdge_Value *params,
                          uint32_t param_len) {
  return WasmEdge_VMAsyncExecute(cxt, WasmEdge_StringWrap(fn, fn_len), params,
                                 param_len);
}

static inline WasmEdge_Async *wasmedgego_VMAsyncExecuteRegistered(
    WasmEdge_VMContext *cxt, const char *mod, uint32_t mod_len, const char *fn,
    uint32_t fn_len, const WasmEdge_Value *params, uint32_t param_len) {
  return WasmEdge_VMAsyncExecuteRegistered(
      cxt, WasmEdge_StringWrap(mod, mod_len), WasmEdge_StringWrap(fn, fn_len),
      params, param_len);
}

static inline const WasmEdge_FunctionTypeContext *
wasmedgego_VMGetFunctionType(const WasmEdge_VMContext *cxt, const char *fn,
                             uint32_t fn_len) {
  return WasmEdge_VMGetFunctionType(cxt, WasmEdge_StringWrap(fn, fn_len));
}

static inline const WasmEdge_FunctionTypeContext *
wasmedgego_VMGetFunctionTypeRegistered(const WasmEdge_VMContext *cxt,
                                       const char *mod, uint32_t mod_len,
                                       const char *fn, uint32_t fn_len) {
  return WasmEdge_VMGetFunctionTypeRegistered(
      cxt, WasmEdge_StringWrap(mod, mod_len), WasmEdge_StringWrap(fn, fn_len));
}

static inline void
wasmedgego_VMDeleteRegisteredModule(const WasmEdge_VMContext *cxt,
                                    const char *mod, uint32_t mod_len) {
  WasmEdge_VMDeleteRegisteredModule(cxt, WasmEdge_StringWrap(mod ? mod : "", mod_len));
}

static inline const WasmEdge_ModuleInstanceContext *
wasmedgego_VMGetRegisteredModule(const WasmEdge_VMContext *cxt, const char *mod,
                                 uint32_t mod_len) {
  return WasmEdge_VMGetRegisteredModule(cxt, WasmEdge_StringWrap(mod, mod_len));
}

static inline const WasmEdge_PluginContext *
wasmedgego_PluginFind(const char *name, uint32_t name_len) {
  return WasmEdge_PluginFind(WasmEdge_StringWrap(name, name_len));
}

static inline WasmEdge_ModuleInstanceContext *
wasmedgego_PluginCreateModule(const WasmEdge_PluginContext *cxt,
                              const char *name, uint32_t name_len) {
  return WasmEdge_PluginCreateModule(cxt, WasmEdge_StringWrap(name, name_len));
}

#endif // WASMEDGE_GO_SHIMS_H
