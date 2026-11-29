// SPDX-License-Identifier: Apache-2.0
#if defined(__linux__) && !defined(_GNU_SOURCE)
#define _GNU_SOURCE // dladdr, dl_iterate_phdr, and REG_RIP
#endif
#include "shims.h"

#ifdef _WIN32
#include <windows.h>
#else
#include <dlfcn.h>
#include <fcntl.h>
#include <pthread.h>
#include <signal.h>
#include <stdatomic.h>
#ifdef __APPLE__
#include <mach-o/loader.h>
#include <sys/ucontext.h>
#else
#include <link.h>
#include <ucontext.h>
#endif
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

// Fault routing (EnableFaultRouting) puts a router on top of WasmEdge's
// handlers. The router sends a fault at a program counter in the image that
// holds the Go code to the base handler. The base handler is Go's handler,
// or a handler that the program installed, such as that of a crash reporter.
// Go's handler turns the fault into a panic. The router sends any other fault
// to WasmEdge's handler, which longjmps out of compiled code.
//
// The router chooses by program counter instead of by thread. The reason is
// that WasmEdge runs asynchronous calls on threads of its own, and Go code
// can fault on any thread.
#if !defined(_WIN32) && (defined(__APPLE__) || defined(__linux__)) &&          \
    (defined(__aarch64__) || defined(__x86_64__))
#define WASMEDGEGO_FAULT_ROUTING 1
#endif

#ifdef WASMEDGEGO_FAULT_ROUTING
typedef void (*faultHandlerFn)(int, siginfo_t *, void *);

// The binding sets these variables before it installs the router:
//   - goTextStart and goTextEnd
//   - wasmedgeImage
//   - wasmedgeHandlers
static _Atomic uintptr_t goTextStart, goTextEnd;
static const void *wasmedgeImage;
static _Atomic(faultHandlerFn) wasmedgeHandlers[3];
static pthread_mutex_t routerMu = PTHREAD_MUTEX_INITIALIZER;
static _Atomic bool routerInstalled;

static int faultIndex(int sig) {
  for (int i = 0; i < 3; i++) {
    if (faultSignals[i] == sig) {
      return i;
    }
  }
  return -1;
}

static uintptr_t faultPC(const void *ctx) {
  const ucontext_t *uc = ctx;
#if defined(__APPLE__) && defined(__aarch64__)
  return (uintptr_t)uc->uc_mcontext->__ss.__pc;
#elif defined(__APPLE__)
  return (uintptr_t)uc->uc_mcontext->__ss.__rip;
#elif defined(__aarch64__)
  return (uintptr_t)uc->uc_mcontext.pc;
#else
  return (uintptr_t)uc->uc_mcontext.gregs[REG_RIP];
#endif
}

static uintptr_t faultSP(const void *ctx) {
  const ucontext_t *uc = ctx;
#if defined(__APPLE__) && defined(__aarch64__)
  return (uintptr_t)uc->uc_mcontext->__ss.__sp;
#elif defined(__APPLE__)
  return (uintptr_t)uc->uc_mcontext->__ss.__rsp;
#elif defined(__aarch64__)
  return (uintptr_t)uc->uc_mcontext.sp;
#else
  return (uintptr_t)uc->uc_mcontext.gregs[REG_RSP];
#endif
}

// onSignalStack reports whether the code that caused the fault ran on the
// signal stack of its thread, as a signal handler does.
static bool onSignalStack(const void *ctx) {
  stack_t ss;
  if (sigaltstack(NULL, &ss) != 0 || (ss.ss_flags & SS_DISABLE)) {
    return false;
  }
  uintptr_t sp = faultSP(ctx), base = (uintptr_t)ss.ss_sp;
  return sp >= base && sp - base < ss.ss_size;
}

// takeDefaultAction ends the process with the default action of sig, for a
// fault that no handler can recover from. It must not return with that action
// installed. An asynchronous signal, such as one from kill or raise, does not
// occur again. Thus, if takeDefaultAction returns, sig stays without the
// router.
static void takeDefaultAction(int sig) {
  struct sigaction dfl;
  memset(&dfl, 0, sizeof(dfl));
  dfl.sa_handler = SIG_DFL;
  sigemptyset(&dfl.sa_mask);
  sigaction(sig, &dfl, NULL);
  sigset_t set;
  sigemptyset(&set);
  sigaddset(&set, sig);
  pthread_sigmask(SIG_UNBLOCK, &set, NULL);
  raise(sig);
}

// defaultFaultAction is the base handler of a fault signal whose base
// handler had SA_RESETHAND and ran.
static const struct sigaction defaultFaultAction;

// asynchronousSignal reports whether sig is a signal that a process sent, as
// kill or raise do, instead of a fault. The router cannot always tell a sent
// signal from a fault. Linux uses nonpositive codes for kill, tkill, queued
// signals, and timers. But macOS reports the code of the last fault of the
// thread, even for a sent signal.
//
// For this reason, on macOS on arm64, the router uses the exception class. A
// fault has the exception class of its abort. A sent signal has the exception
// class of the last exception that the thread took. This is mostly a system
// call (SVC). The arm64 hardware never raises SIGFPE. On macOS on x86-64, the
// router cannot tell a sent signal from a fault.
static bool asynchronousSignal(int sig, const siginfo_t *info,
                               const void *ctx) {
#ifdef __APPLE__
  (void)info;
#ifdef __aarch64__
  const ucontext_t *uc = ctx;
  return sig == SIGFPE ||
         (uc != NULL && ((uc->uc_mcontext->__es.__esr >> 26) & 0x3f) == 0x15);
#else
  (void)sig;
  (void)ctx;
  return false;
#endif
#else
  (void)sig;
  (void)ctx;
  return info != NULL && info->si_code <= 0;
#endif
}

static void faultRouter(int sig, siginfo_t *info, void *ctx) {
  int i = faultIndex(sig);
  const struct sigaction *base = i >= 0 ? baseFaultHandler(i) : NULL;
  // A sent signal is not a fault of the code that it interrupts. Thus, it
  // goes to the handler of the program, whatever code it interrupts, as it
  // does without routing. But if a sent signal arrives on the signal stack, a
  // handler raised it. An example is a one-shot handler that macOS does not
  // report as one, which must not run again. Thus, the signal stays a fault
  // of that handler.
  bool sent = asynchronousSignal(sig, info, ctx) && !onSignalStack(ctx);
  uintptr_t pc = faultPC(ctx);
  if (i >= 0 &&
      (sent ||
       (pc >= atomic_load_explicit(&goTextStart, memory_order_relaxed) &&
        pc < atomic_load_explicit(&goTextEnd, memory_order_relaxed)))) {
    // The handler of the program is Go's handler, or a handler that the
    // program installed later, such as that of a crash reporter.
    for (;;) {
      if (base->sa_handler == SIG_DFL || base->sa_handler == SIG_IGN) {
        if (base->sa_handler == SIG_DFL || !sent) {
          takeDefaultAction(sig);
        }
        return;
      }
      // Only the thread that resets a one-shot action can invoke it. A
      // failed exchange loads its replacement into base for this delivery.
      if (!(base->sa_flags & SA_RESETHAND) ||
          atomic_compare_exchange_strong(&baseFaultHandlers[i], &base,
                                         &defaultFaultAction)) {
        break;
      }
    }
    // The handler expects that the signals in its mask are blocked. Go's
    // handler expects that every signal is blocked. The handler also expects
    // that sig is blocked, unless it has SA_NODEFER. The return from the
    // signal restores the mask of the interrupted code.
    pthread_sigmask(SIG_BLOCK, &base->sa_mask, NULL);
    if ((base->sa_flags & SA_NODEFER) && !sigismember(&base->sa_mask, sig)) {
      sigset_t self;
      sigemptyset(&self);
      sigaddset(&self, sig);
      pthread_sigmask(SIG_UNBLOCK, &self, NULL);
    }
    if (base->sa_flags & SA_SIGINFO) {
      base->sa_sigaction(sig, info, ctx);
    } else {
      base->sa_handler(sig);
    }
    return;
  }
  faultHandlerFn wasmedge =
      i >= 0 ? atomic_load_explicit(&wasmedgeHandlers[i], memory_order_acquire)
             : NULL;
  // WasmEdge's handler faults itself when it gets a fault outside a guest
  // call, because it has no call to unwind from. If the router sends that
  // fault to WasmEdge's handler too, the handler faults again without end.
  if (wasmedge == NULL || onSignalStack(ctx)) {
    takeDefaultAction(sig);
    return;
  }
  // WasmEdge's handler unblocks the signal and longjmps out of compiled code.
  wasmedge(sig, info, ctx);
}

#ifdef __APPLE__
static bool imageText(const void *addr, uintptr_t *start, uintptr_t *end) {
  Dl_info info;
  if (!dladdr(addr, &info) || info.dli_fbase == NULL) {
    return false;
  }
  const struct mach_header_64 *mh = info.dli_fbase;
  if (mh->magic != MH_MAGIC_64) {
    return false;
  }
  const struct load_command *lc = (const void *)(mh + 1);
  for (uint32_t i = 0; i < mh->ncmds; i++) {
    if (lc->cmd == LC_SEGMENT_64) {
      const struct segment_command_64 *seg = (const void *)lc;
      if (strcmp(seg->segname, "__TEXT") == 0) {
        // The mach header starts the __TEXT segment.
        *start = (uintptr_t)mh;
        *end = (uintptr_t)mh + seg->vmsize;
        return true;
      }
    }
    lc = (const void *)((const char *)lc + lc->cmdsize);
  }
  return false;
}
#else
typedef struct {
  uintptr_t addr, start, end;
} textSearch;

static int findText(struct dl_phdr_info *info, size_t size, void *data) {
  (void)size;
  textSearch *s = data;
  for (int i = 0; i < info->dlpi_phnum; i++) {
    const ElfW(Phdr) *ph = &info->dlpi_phdr[i];
    if (ph->p_type != PT_LOAD || !(ph->p_flags & PF_X)) {
      continue;
    }
    uintptr_t lo = info->dlpi_addr + ph->p_vaddr;
    uintptr_t hi = lo + ph->p_memsz;
    if (s->addr >= lo && s->addr < hi) {
      s->start = lo;
      s->end = hi;
      return 1;
    }
  }
  return 0;
}

static bool imageText(const void *addr, uintptr_t *start, uintptr_t *end) {
  textSearch s = {(uintptr_t)addr, 0, 0};
  dl_iterate_phdr(findText, &s);
  *start = s.start;
  *end = s.end;
  return s.end != 0;
}
#endif

static bool isWasmEdgeHandler(const struct sigaction *sa) {
  if (!(sa->sa_flags & SA_SIGINFO) || sa->sa_sigaction == NULL ||
      sa->sa_sigaction == faultRouter) {
    return false;
  }
  for (int i = 0; i < 3; i++) {
    const struct sigaction *base = baseFaultHandler(i);
    if (((savedFaultHandlers[i].sa_flags & SA_SIGINFO) &&
         sa->sa_sigaction == savedFaultHandlers[i].sa_sigaction) ||
        ((base->sa_flags & SA_SIGINFO) &&
         sa->sa_sigaction == base->sa_sigaction)) {
      return false;
    }
  }
  Dl_info info;
  return dladdr((const void *)sa->sa_sigaction, &info) &&
         info.dli_fbase == wasmedgeImage;
}

static void routerAction(int i, struct sigaction *router) {
  memset(router, 0, sizeof(*router));
  router->sa_sigaction = faultRouter;
  // The kernel discards an ignored signal, so it interrupts no system call.
  // The router, which ignores it instead, restarts the ones that it can.
  const struct sigaction *base = baseFaultHandler(i);
  router->sa_flags =
      SA_SIGINFO | SA_ONSTACK |
      (base->sa_handler == SIG_IGN ? SA_RESTART : base->sa_flags & SA_RESTART);
  sigemptyset(&router->sa_mask);
}

static void installRouterLocked(void) {
  for (int i = 0; i < 3; i++) {
    struct sigaction router;
    routerAction(i, &router);
    sigaction(faultSignals[i], &router, NULL);
  }
}
#endif

// wasmedgego_PrepareFaultRouting locates the code of Go and of WasmEdge. It
// returns false where fault routing is unsupported.
bool wasmedgego_PrepareFaultRouting(void) {
#ifdef WASMEDGEGO_FAULT_ROUTING
  if (!faultHandlersSaved) {
    return false;
  }
  void *wasmedge = dlsym(RTLD_DEFAULT, "WasmEdge_VersionGet");
  Dl_info info;
  if (wasmedge == NULL || !dladdr(wasmedge, &info)) {
    return false;
  }
  wasmedgeImage = info.dli_fbase;
  // The cgo export wrappers lie in the image of the Go code.
  uintptr_t start, end;
  if (!imageText((const void *)goHostFuncInvoke, &start, &end)) {
    return false;
  }
  atomic_store_explicit(&goTextStart, start, memory_order_relaxed);
  atomic_store_explicit(&goTextEnd, end, memory_order_relaxed);
  return true;
#else
  return false;
#endif
}

// wasmedgego_InstallFaultRouter runs in a host function that a compiled call
// made, so the fault signals have WasmEdge's handlers. It puts the router on
// top of these handlers, or returns false if a fault signal has another
// handler.
bool wasmedgego_InstallFaultRouter(void) {
#ifdef WASMEDGEGO_FAULT_ROUTING
  pthread_mutex_lock(&routerMu);
  faultHandlerFn handlers[3];
  for (int i = 0; i < 3; i++) {
    struct sigaction cur;
    if (sigaction(faultSignals[i], NULL, &cur) != 0 ||
        !isWasmEdgeHandler(&cur)) {
      pthread_mutex_unlock(&routerMu);
      return false;
    }
    handlers[i] = cur.sa_sigaction;
  }
  for (int i = 0; i < 3; i++) {
    atomic_store_explicit(&wasmedgeHandlers[i], handlers[i],
                          memory_order_release);
  }
  installRouterLocked();
  atomic_store(&routerInstalled, true);
  pthread_mutex_unlock(&routerMu);
  return true;
#else
  return false;
#endif
}

// wasmedgego_EnsureFaultRouter restores the router if a compiled call reset
// the handlers to the default action. It returns false if another handler
// replaced the router. A compiled call that ends while routing starts can
// reset the handlers.
bool wasmedgego_EnsureFaultRouter(void) {
#ifdef WASMEDGEGO_FAULT_ROUTING
  pthread_mutex_lock(&routerMu);
  bool reset = false, routed = true;
  for (int i = 0; i < 3; i++) {
    struct sigaction cur;
    if (sigaction(faultSignals[i], NULL, &cur) != 0) {
      routed = false;
    } else if (!(cur.sa_flags & SA_SIGINFO) && cur.sa_handler == SIG_DFL) {
      reset = true;
    } else if (!(cur.sa_flags & SA_SIGINFO) ||
               cur.sa_sigaction != faultRouter) {
      routed = false;
    }
  }
  if (routed && reset) {
    installRouterLocked();
  }
  pthread_mutex_unlock(&routerMu);
  return routed;
#else
  return false;
#endif
}

// wasmedgego_ForgetFaultRouter records that routing failed to start, which
// leaves the fault signals with the handlers that they had before.
void wasmedgego_ForgetFaultRouter(void) {
#ifdef WASMEDGEGO_FAULT_ROUTING
  atomic_store(&routerInstalled, false);
#endif
}

// parksFaultRouter marks the thread of the compiled call that fault routing
// parks. The guest calls of this thread start while other guest calls wait
// for routing to start.
static _Thread_local bool parksFaultRouter;

void wasmedgego_SetParksFaultRouter(bool parks) { parksFaultRouter = parks; }

bool wasmedgego_ParksFaultRouter(void) { return parksFaultRouter; }

#ifndef _WIN32
// wasmedgego_IsFaultRouter reports whether sa is the fault router, which is
// not a handler of the program.
bool wasmedgego_IsFaultRouter(const struct sigaction *sa) {
#ifdef WASMEDGEGO_FAULT_ROUTING
  return (sa->sa_flags & SA_SIGINFO) && sa->sa_sigaction == faultRouter;
#else
  (void)sa;
  return false;
#endif
}

// wasmedgego_BaseFaultHandler copies to sa the handler that fault signal sig
// has while no guest code runs and nothing compiles. This is Go's handler, as
// the binding saved it at init, or a handler that the program installed
// later. It returns false for another signal.
bool wasmedgego_BaseFaultHandler(int sig, struct sigaction *sa) {
#ifdef WASMEDGEGO_FAULT_ROUTING
  // The router stays on top of WasmEdge's handlers once routing is on.
  int index = faultIndex(sig);
  if (index >= 0 && atomic_load(&routerInstalled)) {
    routerAction(index, sa);
    return true;
  }
#endif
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

// wasmedgego_CallbackExecutors stores up to len of the executors whose
// callbacks this thread runs, innermost first, and returns how many it runs.
uint32_t wasmedgego_CallbackExecutors(const WasmEdge_ExecutorContext **out,
                                      uint32_t len) {
  uint32_t n = 0;
  for (const ExecutorCallback *it = callbackStack; it; it = it->outer, n++) {
    if (n < len) {
      out[n] = it->executor;
    }
  }
  return n;
}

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

WasmEdge_Result wasmedgego_HostFuncInvoke(
    void *This, void *Data, const WasmEdge_CallingFrameContext *CallFrameCxt,
    const WasmEdge_Value *Params, const uint32_t ParamLen,
    WasmEdge_Value *Returns, const uint32_t ReturnLen) {
  (void)Data;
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
