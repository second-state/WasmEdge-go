//go:build !windows

package sigtest

/*
#include <pthread.h>
#include <signal.h>
#include <stdatomic.h>
#include <stdbool.h>
#include <string.h>

static struct sigaction previous[32];
static atomic_int hits;

// foreign represents a handler that the program installs, such as that of a
// crash reporter. It passes the signals to the previous handler.
static void foreign(int sig, siginfo_t *info, void *ctx) {
  atomic_fetch_add(&hits, 1);
  if (previous[sig].sa_flags & SA_SIGINFO) {
    previous[sig].sa_sigaction(sig, info, ctx);
  }
}

static int installForeign(int sig) {
  struct sigaction sa;
  memset(&sa, 0, sizeof(sa));
  sa.sa_sigaction = foreign;
  sa.sa_flags = SA_SIGINFO | SA_ONSTACK;
  sigfillset(&sa.sa_mask);
  return sigaction(sig, &sa, &previous[sig]);
}

static bool isForeign(int sig) {
  struct sigaction cur;
  return sigaction(sig, NULL, &cur) == 0 && (cur.sa_flags & SA_SIGINFO) &&
         cur.sa_sigaction == foreign;
}

static bool isDefault(int sig) {
  struct sigaction cur;
  return sigaction(sig, NULL, &cur) == 0 && !(cur.sa_flags & SA_SIGINFO) &&
         cur.sa_handler == SIG_DFL;
}

static int installDisposition(int sig, bool ignore) {
  struct sigaction sa = {0};
  sa.sa_handler = ignore ? SIG_IGN : SIG_DFL;
  sigemptyset(&sa.sa_mask);
  return sigaction(sig, &sa, NULL);
}

static int unblockInHandler(int sig, int member) {
  struct sigaction sa;
  if (sigaction(sig, NULL, &sa) != 0 || sigdelset(&sa.sa_mask, member) != 0) {
    return -1;
  }
  return sigaction(sig, &sa, NULL);
}

static bool blocksInHandler(int sig, int member) {
  struct sigaction sa;
  return sigaction(sig, NULL, &sa) == 0 && sigismember(&sa.sa_mask, member) == 1;
}

static int faultSignal;

// raiseFault runs on the signal stack as the handler of a signal that another
// library installed. Then it gets faultSignal asynchronously.
static void raiseFault(int sig) {
  (void)sig;
  sigset_t set;
  sigemptyset(&set);
  sigaddset(&set, faultSignal);
  pthread_sigmask(SIG_UNBLOCK, &set, NULL);
  raise(faultSignal);
}

static int installFaultRaiser(int trigger, int fault) {
  faultSignal = fault;
  struct sigaction sa;
  memset(&sa, 0, sizeof(sa));
  sa.sa_handler = raiseFault;
  sa.sa_flags = SA_ONSTACK;
  sigemptyset(&sa.sa_mask);
  return sigaction(trigger, &sa, NULL);
}

static int raiseSignal(int sig) { return raise(sig); }
*/
import "C"

import (
	"fmt"
	"syscall"
)

// InstallForeign installs a handler of sig, as the program can. The new
// handler passes the signals to the previous handler.
func InstallForeign(sig syscall.Signal) error {
	if C.installForeign(C.int(sig)) != 0 {
		return fmt.Errorf("sigaction(%v) failed", sig)
	}
	return nil
}

// IsForeign reports whether the handler of sig is that of InstallForeign.
func IsForeign(sig syscall.Signal) bool { return bool(C.isForeign(C.int(sig))) }

// IsDefault reports whether sig has the default action.
func IsDefault(sig syscall.Signal) bool { return bool(C.isDefault(C.int(sig))) }

// InstallDisposition installs SIG_IGN for sig if ignore is true, and SIG_DFL
// otherwise.
func InstallDisposition(sig syscall.Signal, ignore bool) error {
	if C.installDisposition(C.int(sig), C.bool(ignore)) != 0 {
		return fmt.Errorf("setting disposition for %v failed", sig)
	}
	return nil
}

// UnblockInHandler removes member from the mask of the handler of sig and
// keeps the flags of the handler.
func UnblockInHandler(sig, member syscall.Signal) error {
	if C.unblockInHandler(C.int(sig), C.int(member)) != 0 {
		return fmt.Errorf("updating mask for %v failed", sig)
	}
	return nil
}

func BlocksInHandler(sig, member syscall.Signal) bool {
	return bool(C.blocksInHandler(C.int(sig), C.int(member)))
}

// InstallFaultRaiser installs a handler of trigger that raises fault on the
// signal stack. This is one way for an asynchronous fault signal to arrive
// there.
func InstallFaultRaiser(trigger, fault syscall.Signal) error {
	if C.installFaultRaiser(C.int(trigger), C.int(fault)) != 0 {
		return fmt.Errorf("sigaction(%v) failed", trigger)
	}
	return nil
}

// Raise raises sig on the thread that calls it.
func Raise(sig syscall.Signal) { C.raiseSignal(C.int(sig)) }
