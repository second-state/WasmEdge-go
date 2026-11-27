// SPDX-License-Identifier: Apache-2.0
#if defined(__linux__) && !defined(_GNU_SOURCE)
#define _GNU_SOURCE // dladdr and RTLD_DEFAULT
#endif
#include "shims.h"

#include <stdio.h>
#ifdef _WIN32
#include <windows.h>
#else
#include <dlfcn.h>
#include <signal.h>

// LLVM, which WasmEdge links, installs one-shot handlers of most signals while
// it compiles and links, and leaves them installed. SIGUSR1 then no longer
// reaches Go. SIGHUP or SIGTERM makes LLVM reinstall every handler that it
// replaced. This is also true for the handlers of the fault signals while
// compiled code runs.
enum { compileSignals = 32 };
static struct sigaction savedCompileHandlers[compileSignals];
static bool compileHandlerSaved[compileSignals];

// inImageOf reports whether fn lies in the image that defines symbol.
static bool inImageOf(const char *symbol, const void *fn) {
  void *defined = dlsym(RTLD_DEFAULT, symbol);
  Dl_info image, handler;
  return defined != NULL && dladdr(defined, &image) && dladdr(fn, &handler) &&
         handler.dli_fbase == image.dli_fbase;
}

// inNativeImage reports whether the handler of sa lies in the image of
// WasmEdge or in the image of LLVM. LLVM has an image of its own if WasmEdge
// links it as a shared library. Builds against the LLVM of a distribution or
// of Homebrew do this.
static bool inNativeImage(const struct sigaction *sa) {
  const void *fn = (sa->sa_flags & SA_SIGINFO) ? (const void *)sa->sa_sigaction
                                               : (const void *)sa->sa_handler;
  if (fn == NULL || fn == (const void *)SIG_DFL ||
      fn == (const void *)SIG_IGN) {
    return false;
  }
  return inImageOf("WasmEdge_VersionGet", fn) ||
         inImageOf("LLVMContextCreate", fn);
}

bool wasmedgego_BaseFaultHandler(int sig, struct sigaction *sa);
bool wasmedgego_SameBaseFaultHandler(int sig, const struct sigaction *sa);
bool wasmedgego_IsFaultRouter(const struct sigaction *sa);
void wasmedgego_AdoptFaultHandler(int sig, const struct sigaction *sa);
#endif

// wasmedgego_AdoptFaultHandlers makes the current handler of each fault
// signal its base handler. The binding restores the base handler after
// native code replaces it. The base handler stays the same if the current
// handler is one of these:
//   - a handler of native code
//   - the fault router
//   - the base handler
//   - the default action, if keepDefault is true
//
// The program can install its own handlers after the binding saved Go's.
// Examples are the handlers of a crash reporter, and a handler of SIGBUS
// alone for mapped files.
//
// wasmedgego_AdoptFaultHandlers runs as the guest calls or the compilations
// start. The default action can be the program's only while no guest call or
// compilation runs. The reason is that a compiled call that just ended leaves
// the default action installed.
void wasmedgego_AdoptFaultHandlers(bool keepDefault) {
#ifndef _WIN32
  static const int faults[] = {SIGSEGV, SIGBUS, SIGFPE};
  for (int i = 0; i < 3; i++) {
    struct sigaction cur;
    if (sigaction(faults[i], NULL, &cur) != 0 ||
        wasmedgego_IsFaultRouter(&cur) ||
        (keepDefault && !(cur.sa_flags & SA_SIGINFO) &&
         cur.sa_handler == SIG_DFL) ||
        wasmedgego_SameBaseFaultHandler(faults[i], &cur) ||
        inNativeImage(&cur)) {
      continue;
    }
    wasmedgego_AdoptFaultHandler(faults[i], &cur);
  }
#else
  (void)keepDefault;
#endif
}

void wasmedgego_SaveCompileHandlers(void) {
#ifndef _WIN32
  for (int sig = 1; sig < compileSignals; sig++) {
    compileHandlerSaved[sig] =
        sig != SIGKILL && sig != SIGSTOP &&
        sigaction(sig, NULL, &savedCompileHandlers[sig]) == 0;
  }
#endif
}

// wasmedgego_RestoreCompileHandlers restores each handler that native code
// replaced since wasmedgego_SaveCompileHandlers. It skips the fault signals
// unless faults is true, because WasmEdge installs its own handlers of these
// signals while compiled code runs.
//
// A fault signal gets its saved handler back only if that handler is not the
// default action and native code did not install it. Native code installed
// it if a compiled call ran as the compilation started. In the other cases,
// the fault signal gets its base handler.
void wasmedgego_RestoreCompileHandlers(bool faults) {
#ifndef _WIN32
  for (int sig = 1; sig < compileSignals; sig++) {
    bool fault = sig == SIGSEGV || sig == SIGBUS || sig == SIGFPE;
    const struct sigaction *saved = &savedCompileHandlers[sig];
    struct sigaction cur, base;
    if (!compileHandlerSaved[sig] || (fault && !faults) ||
        sigaction(sig, NULL, &cur) != 0 || !inNativeImage(&cur)) {
      continue;
    }
    bool savedDefault =
        !(saved->sa_flags & SA_SIGINFO) && saved->sa_handler == SIG_DFL;
    if (!fault || (!savedDefault && !inNativeImage(saved))) {
      sigaction(sig, saved, NULL);
    } else if (wasmedgego_BaseFaultHandler(sig, &base)) {
      sigaction(sig, &base, NULL);
    }
  }
#else
  (void)faults;
#endif
}

// wasmedgego_RestoreNativeFaultHandlers gives its base handler to each fault
// signal whose handler lies in the image of WasmEdge or LLVM. A compilation
// that ended while guest code ran left LLVM's handlers of these signals.
// These handlers must not stay once no guest code runs. If a fault occurs,
// they raise it again under the handler that LLVM replaced, which can be the
// default action.
void wasmedgego_RestoreNativeFaultHandlers(void) {
#ifndef _WIN32
  static const int faults[] = {SIGSEGV, SIGBUS, SIGFPE};
  for (int i = 0; i < 3; i++) {
    struct sigaction cur, base;
    if (sigaction(faults[i], NULL, &cur) == 0 && inNativeImage(&cur) &&
        wasmedgego_BaseFaultHandler(faults[i], &base)) {
      sigaction(faults[i], &base, NULL);
    }
  }
#endif
}

// The drivers write through the C runtime of WasmEdge. On Windows, this is
// the UCRT of the MSVC build of WasmEdge. MinGW can link the binding to a
// different C runtime.
void wasmedgego_FlushStdout(void) {
  fflush(stdout);
#ifdef _WIN32
  HMODULE ucrt = GetModuleHandleW(L"ucrtbase.dll");
  if (ucrt) {
    typedef int(__cdecl * FlushAll)(void);
    FlushAll flushAll = (FlushAll)GetProcAddress(ucrt, "_flushall");
    if (flushAll) {
      flushAll();
    }
  }
#endif
}
