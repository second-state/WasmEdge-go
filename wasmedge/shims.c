// SPDX-License-Identifier: Apache-2.0
#if defined(__linux__) && !defined(_GNU_SOURCE)
#define _GNU_SOURCE // pthread_getattr_np
#endif
#include "shims.h"

#ifdef _WIN32
#include <windows.h>
#else
#include <fcntl.h>
#include <pthread.h>
#include <signal.h>
#include <stdatomic.h>
#endif

extern uint32_t goHostFuncInvoke(uintptr_t id,
                                 WasmEdge_CallingFrameContext *frame,
                                 WasmEdge_Value *params, uint32_t param_len,
                                 WasmEdge_Value *returns, uint32_t return_len);

extern void goModuleHostDataFinalizer(uintptr_t id);

extern void goLogCallback(WasmEdge_LogLevel level, int64_t unix_sec,
                          uint64_t thread_id, const char *logger_buf,
                          uint32_t logger_len, const char *msg_buf,
                          uint32_t msg_len);

extern void goPreHostFuncHook(uintptr_t id);
extern void goPostHostFuncHook(uintptr_t id);

#ifdef _WIN32
static void __cdecl ignoreInvalidFd(const wchar_t *expression,
                                    const wchar_t *function,
                                    const wchar_t *file, unsigned int line,
                                    uintptr_t reserved) {
  (void)expression;
  (void)function;
  (void)file;
  (void)line;
  (void)reserved;
}

static intptr_t resolveCRTFd(int32_t fd) {
  // The public MSVC DLL uses the UCRT. MinGW can use another CRT. With the
  // default handler, an invalid descriptor ends the process.
  HMODULE ucrt = GetModuleHandleW(L"ucrtbase.dll");
  if (!ucrt) {
    return -1;
  }
  typedef _invalid_parameter_handler(__cdecl *SetHandler)(
      _invalid_parameter_handler);
  typedef intptr_t(__cdecl *GetHandle)(int);
  SetHandler setHandler = (SetHandler)GetProcAddress(
      ucrt, "_set_thread_local_invalid_parameter_handler");
  GetHandle getHandle = (GetHandle)GetProcAddress(ucrt, "_get_osfhandle");
  if (!setHandler || !getHandle) {
    return -1;
  }
  _invalid_parameter_handler previous = setHandler(ignoreInvalidFd);
  intptr_t result = getHandle(fd);
  setHandler(previous);
  return result;
}
#endif

#ifndef _WIN32
// WasmEdge installs its own handlers of these signals while compiled code
// runs, and resets them to the default action afterwards.
static const int faultSignals[] = {SIGSEGV, SIGBUS, SIGFPE};
// savedFaultHandlers holds Go's handlers, as the binding saved them at init.
static struct sigaction savedFaultHandlers[3];
static bool faultHandlersSaved;
// baseFaultHandlers holds the handler that each fault signal has while no
// guest code runs and nothing compiles. At first, this is Go's handler. After
// that, it can be a handler that the program installed, such as that of a
// crash reporter. The binding never frees a replaced handler, because a
// signal handler can still read it. Writers hold baseFaultMu.
static _Atomic(const struct sigaction *) baseFaultHandlers[3];
static pthread_mutex_t baseFaultMu = PTHREAD_MUTEX_INITIALIZER;

static const struct sigaction *baseFaultHandler(int i) {
  return atomic_load_explicit(&baseFaultHandlers[i], memory_order_acquire);
}

static bool sameFaultAction(const struct sigaction *a, const struct sigaction *b) {
  if (a->sa_flags != b->sa_flags ||
      ((a->sa_flags & SA_SIGINFO) ? a->sa_sigaction != b->sa_sigaction
                                  : a->sa_handler != b->sa_handler)) {
    return false;
  }
  // sigset_t can contain padding and unused bits.
  for (int sig = 1; sig < NSIG; sig++) {
    if (sigismember(&a->sa_mask, sig) != sigismember(&b->sa_mask, sig)) {
      return false;
    }
  }
  return true;
}

// setBaseFaultHandler makes sa the base handler of fault signal i. The
// caller holds baseFaultMu.
static void setBaseFaultHandler(int i, const struct sigaction *sa) {
  const struct sigaction *base = baseFaultHandler(i);
  if (base != NULL && sameFaultAction(base, sa)) {
    return;
  }
  struct sigaction *copy = malloc(sizeof(*copy));
  if (copy == NULL) {
    return;
  }
  *copy = *sa;
  atomic_store_explicit(&baseFaultHandlers[i], copy, memory_order_release);
}
#endif

void wasmedgego_SaveFaultHandlers(void) {
#ifndef _WIN32
  pthread_mutex_lock(&baseFaultMu);
  bool saved = true;
  for (int i = 0; i < 3 && saved; i++) {
    saved = sigaction(faultSignals[i], NULL, &savedFaultHandlers[i]) == 0;
    if (saved) {
      setBaseFaultHandler(i, &savedFaultHandlers[i]);
    }
  }
  faultHandlersSaved = saved && baseFaultHandler(0) != NULL &&
                       baseFaultHandler(1) != NULL &&
                       baseFaultHandler(2) != NULL;
  pthread_mutex_unlock(&baseFaultMu);
#endif
}

#ifndef _WIN32
// wasmedgego_AdoptFaultHandler makes sa, a handler of fault signal sig that
// the program installed, the base handler of sig.
void wasmedgego_AdoptFaultHandler(int sig, const struct sigaction *sa) {
  for (int i = 0; i < 3; i++) {
    if (faultSignals[i] == sig && faultHandlersSaved) {
      pthread_mutex_lock(&baseFaultMu);
      setBaseFaultHandler(i, sa);
      pthread_mutex_unlock(&baseFaultMu);
    }
  }
}

// wasmedgego_SameBaseFaultHandler reports whether sa is the base handler of
// fault signal sig.
bool wasmedgego_SameBaseFaultHandler(int sig, const struct sigaction *sa) {
  for (int i = 0; i < 3; i++) {
    if (faultSignals[i] == sig && faultHandlersSaved) {
      const struct sigaction *base = baseFaultHandler(i);
      return sameFaultAction(base, sa);
    }
  }
  return false;
}
#endif

void wasmedgego_RestoreFaultHandlers(void) {
#ifndef _WIN32
  if (!faultHandlersSaved) {
    return;
  }
  for (int i = 0; i < 3; i++) {
    struct sigaction current;
    if (sigaction(faultSignals[i], NULL, &current) == 0 &&
        !(current.sa_flags & SA_SIGINFO) && current.sa_handler == SIG_DFL) {
      sigaction(faultSignals[i], baseFaultHandler(i), NULL);
    }
  }
#endif
}

#ifndef _WIN32
// wasmedgego_BaseFaultHandler copies to sa the handler that fault signal sig
// has while no guest code runs and nothing compiles. This is Go's handler, as
// the binding saved it at init, or a handler that the program installed
// later. It returns false for another signal.
bool wasmedgego_BaseFaultHandler(int sig, struct sigaction *sa) {
  for (int i = 0; i < 3; i++) {
    if (faultSignals[i] == sig && faultHandlersSaved) {
      *sa = *baseFaultHandler(i);
      return true;
    }
  }
  return false;
}
#endif

static _Thread_local const wasmedgego_InstantiationFrame *instantiations;

void wasmedgego_PushInstantiation(wasmedgego_InstantiationFrame *frame,
                                  const WasmEdge_StoreContext *store) {
  frame->store = store;
  frame->prev = instantiations;
  instantiations = frame;
}

void wasmedgego_PopInstantiation(const wasmedgego_InstantiationFrame *frame) {
  instantiations = frame->prev;
}

bool wasmedgego_InstantiatesInto(const WasmEdge_StoreContext *store) {
  for (const wasmedgego_InstantiationFrame *f = instantiations; f != NULL;
       f = f->prev) {
    if (f->store == store) {
      return true;
    }
  }
  return false;
}

bool wasmedgego_WASIResolveFd(int32_t fd, bool custom, uint64_t *handler) {
  if (fd < 0 || (!custom && fd > 2)) {
    return false;
  }
#ifdef _WIN32
  static const DWORD stdio[] = {STD_INPUT_HANDLE, STD_OUTPUT_HANDLE,
                               STD_ERROR_HANDLE};
  intptr_t native = custom ? resolveCRTFd(fd)
                           : (intptr_t)GetStdHandle(stdio[fd]);
  if (native == -1 || native == -2) {
    return false;
  }
  *handler = (uint64_t)native;
#else
  if (custom && fcntl(fd, F_GETFD) == -1) {
    return false;
  }
  *handler = (uint64_t)fd;
#endif
  return true;
}

// Go callbacks run on the native thread that entered the bridge. Save the
// previous executor so callbacks can invoke a different executor recursively.
typedef struct ExecutorCallback {
  const WasmEdge_ExecutorContext *executor;
  const struct ExecutorCallback *outer;
} ExecutorCallback;

static _Thread_local const ExecutorCallback *callbackStack;
static _Thread_local const WasmEdge_ExecutorContext *cancellationProbeExecutor;

bool wasmedgego_InAnyExecutorCallback(void) {
  return callbackStack != NULL || cancellationProbeExecutor != NULL;
}

// The binding marks the thread that runs a log callback, so that
// SetLogCallback does not wait for the callback that calls it.
static _Thread_local bool logCallbackThread;

void wasmedgego_SetInLogCallback(bool in) { logCallbackThread = in; }

bool wasmedgego_InLogCallback(void) { return logCallbackThread; }

bool wasmedgego_InExecutorCallback(const WasmEdge_ExecutorContext *executor) {
  if (cancellationProbeExecutor == executor) {
    return true;
  }
  for (const ExecutorCallback *it = callbackStack; it; it = it->outer) {
    if (it->executor == executor) {
      return true;
    }
  }
  return false;
}

static WasmEdge_Result cancellationNoop(
    void *data, const WasmEdge_CallingFrameContext *frame,
    const WasmEdge_Value *params, WasmEdge_Value *returns) {
  (void)data;
  (void)frame;
  (void)params;
  (void)returns;
  return WasmEdge_Result_Success;
}

WasmEdge_FunctionInstanceContext *wasmedgego_NewCancellationProbe(void) {
  WasmEdge_FunctionTypeContext *type =
      WasmEdge_FunctionTypeCreate(NULL, 0, NULL, 0);
  if (!type) {
    return NULL;
  }
  WasmEdge_FunctionInstanceContext *probe =
      WasmEdge_FunctionInstanceCreate(type, cancellationNoop, NULL, 0);
  WasmEdge_FunctionTypeDelete(type);
  return probe;
}

void wasmedgego_DrainCancellation(
    WasmEdge_ExecutorContext *executor,
    const WasmEdge_FunctionInstanceContext *probe) {
  // The executor checks the token at function entry. A zero-cost host function
  // consumes it and dispatches no metered Wasm instruction.
  const WasmEdge_ExecutorContext *previous = cancellationProbeExecutor;
  cancellationProbeExecutor = executor;
  WasmEdge_ExecutorInvoke(executor, probe, NULL, 0, NULL, 0);
  cancellationProbeExecutor = previous;
}

WasmEdge_Result wasmedgego_ExecutorInvokeFor(
    WasmEdge_ExecutorContext *executor,
    const WasmEdge_FunctionInstanceContext *fn, const WasmEdge_Value *params,
    uint32_t param_len, WasmEdge_Value *returns, uint32_t return_len,
    const WasmEdge_ExecutorContext *owner) {
  if (!owner) {
    return WasmEdge_ExecutorInvoke(executor, fn, params, param_len, returns,
                                   return_len);
  }
  // Callbacks of this call run on behalf of the owner's executor. The caller
  // holds the gate of that executor, so the callbacks must see it as their
  // caller.
  ExecutorCallback callback = {owner, callbackStack};
  callbackStack = &callback;
  WasmEdge_Result res = WasmEdge_ExecutorInvoke(executor, fn, params,
                                                param_len, returns, return_len);
  callbackStack = callback.outer;
  return res;
}

// Guest calls that nest in host callbacks share the native stack of one
// thread. WasmEdge limits the use of this stack only for compiled guest code.
// There it keeps the same margin free.
enum { stackMargin = 64 << 10 };

// stackNearlyFull reports whether less than stackMargin bytes of the stack of
// this thread are free.
static bool stackNearlyFull(void) {
  const uintptr_t sp = (uintptr_t)__builtin_frame_address(0);
#if defined(_WIN32)
  ULONG_PTR low, high;
  GetCurrentThreadStackLimits(&low, &high);
#elif defined(__APPLE__)
  const pthread_t self = pthread_self();
  const uintptr_t high = (uintptr_t)pthread_get_stackaddr_np(self);
  const uintptr_t low = high - pthread_get_stacksize_np(self);
#else
  // Ask only once, because the answer for the main thread comes from
  // /proc/self/maps.
  static _Thread_local uintptr_t low, high;
  static _Thread_local bool asked;
  pthread_attr_t attr;
  if (!asked && pthread_getattr_np(pthread_self(), &attr) == 0) {
    void *start;
    size_t size;
    if (pthread_attr_getstack(&attr, &start, &size) == 0) {
      low = (uintptr_t)start;
      high = low + size;
    }
    pthread_attr_destroy(&attr);
  }
  asked = true;
#endif
  return low < sp && sp <= high && sp - low < stackMargin;
}

WasmEdge_Result wasmedgego_HostFuncInvoke(
    void *This, void *Data, const WasmEdge_CallingFrameContext *CallFrameCxt,
    const WasmEdge_Value *Params, const uint32_t ParamLen,
    WasmEdge_Value *Returns, const uint32_t ReturnLen) {
  (void)Data;
  if (stackNearlyFull()) {
    return WasmEdge_ResultGen(WasmEdge_ErrCategory_WASM,
                              WasmEdge_ErrCode_CallStackExhausted);
  }
  ExecutorCallback callback = {WasmEdge_CallingFrameGetExecutor(CallFrameCxt),
                               callbackStack};
  callbackStack = &callback;
  uint32_t code = goHostFuncInvoke(
      (uintptr_t)This, (WasmEdge_CallingFrameContext *)CallFrameCxt,
      (WasmEdge_Value *)Params, ParamLen, Returns, ReturnLen);
  callbackStack = callback.outer;
  WasmEdge_Result res;
  res.Code = code;
  return res;
}

void wasmedgego_ModuleHostDataFinalizer(void *Data) {
  goModuleHostDataFinalizer((uintptr_t)Data);
}

void wasmedgego_LogCallback(const WasmEdge_LogMessage *Message) {
  if (Message == NULL) {
    return;
  }
  goLogCallback(Message->Level, (int64_t)Message->Time, Message->ThreadId,
                Message->LoggerName.Buf, Message->LoggerName.Length,
                Message->Message.Buf, Message->Message.Length);
}

void wasmedgego_PreHostFuncHook(void *Data) {
  const WasmEdge_ExecutorContext *executor = Data;
  if (executor == cancellationProbeExecutor) {
    return;
  }
  ExecutorCallback callback = {executor, callbackStack};
  callbackStack = &callback;
  goPreHostFuncHook((uintptr_t)Data);
  callbackStack = callback.outer;
}

void wasmedgego_PostHostFuncHook(void *Data) {
  const WasmEdge_ExecutorContext *executor = Data;
  if (executor == cancellationProbeExecutor) {
    return;
  }
  ExecutorCallback callback = {executor, callbackStack};
  callbackStack = &callback;
  goPostHostFuncHook((uintptr_t)Data);
  callbackStack = callback.outer;
}
