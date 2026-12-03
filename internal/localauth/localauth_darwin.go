//go:build darwin && cgo

package localauth

/*
#cgo CFLAGS: -x objective-c -fobjc-arc
#cgo LDFLAGS: -framework LocalAuthentication -framework Foundation
#include <stdlib.h>
#import <Foundation/Foundation.h>
#import <LocalAuthentication/LocalAuthentication.h>

static void *mb_la_new(void) {
	LAContext *c = [[LAContext alloc] init];
	return (__bridge_retained void *)c;
}

static void mb_la_free(void *p) {
	LAContext *c = (__bridge_transfer LAContext *)p;
	c = nil;
}

static void mb_la_invalidate(void *p) {
	[(__bridge LAContext *)p invalidate];
}

static char *mb_copy_error(NSError *e) {
	if (e == nil) {
		return NULL;
	}
	NSString *s = [NSString stringWithFormat:@"%@ (%@ %ld)", e.localizedDescription, e.domain, (long)e.code];
	return strdup(s.UTF8String);
}

// mb_la_evaluate shows the device-owner prompt and blocks until it is
// answered. It returns 0 on success, otherwise the LAError code (or
// MB_LA_NO_ERROR when LocalAuthentication gave none), with a malloc'd
// description in *msg.
#define MB_LA_NO_ERROR 1
static long mb_la_evaluate(void *p, const char *reason, int *stage, char **msg) {
	@autoreleasepool {
		LAContext *c = (__bridge LAContext *)p;
		NSError *err = nil;
		*stage = 0;
		if (![c canEvaluatePolicy:LAPolicyDeviceOwnerAuthentication error:&err]) {
			*msg = mb_copy_error(err);
			return err ? (long)err.code : MB_LA_NO_ERROR;
		}
		*stage = 1;
		__block long code = 0;
		__block char *desc = NULL;
		dispatch_semaphore_t sem = dispatch_semaphore_create(0);
		[c evaluatePolicy:LAPolicyDeviceOwnerAuthentication
		  localizedReason:[NSString stringWithUTF8String:reason]
		            reply:^(BOOL ok, NSError *e) {
			if (!ok) {
				code = e ? (long)e.code : MB_LA_NO_ERROR;
				desc = mb_copy_error(e);
			}
			dispatch_semaphore_signal(sem);
		}];
		dispatch_semaphore_wait(sem, DISPATCH_TIME_FOREVER);
		*msg = desc;
		return code;
	}
}
*/
import "C"

import (
	"context"
	"fmt"
	"time"
	"unsafe"
)

// LAError codes (LocalAuthentication/LAError.h).
const (
	laAuthenticationFailed = -1
	laUserCancel           = -2
	laUserFallback         = -3
	laSystemCancel         = -4
	laPasscodeNotSet       = -5
	laBiometryNotAvailable = -6
	laBiometryNotEnrolled  = -7
	laBiometryLockout      = -8
	laAppCancel            = -9
	laInvalidContext       = -10
	laNotInteractive       = -1004
)

// invalidateGrace is how long evaluate waits for the prompt's reply after
// dismissing it.
const invalidateGrace = 5 * time.Second

func evaluate(ctx context.Context, reason string) error {
	p := C.mb_la_new()
	creason := C.CString(reason)
	type result struct {
		code  int
		stage int
		msg   string
	}
	done := make(chan result, 1)
	go func() {
		var stage C.int
		var msg *C.char
		code := C.mb_la_evaluate(p, creason, &stage, &msg)
		r := result{code: int(code), stage: int(stage)}
		if msg != nil {
			r.msg = C.GoString(msg)
			C.free(unsafe.Pointer(msg))
		}
		C.free(unsafe.Pointer(creason))
		done <- r
	}()
	select {
	case r := <-done:
		C.mb_la_free(p)
		return mapError(r.code, r.stage, r.msg)
	case <-ctx.Done():
		// Dismiss the prompt; the reply then arrives with LAErrorAppCancel.
		// The context is freed only once the evaluating goroutine is done
		// with it.
		C.mb_la_invalidate(p)
		select {
		case <-done:
			C.mb_la_free(p)
		case <-time.After(invalidateGrace):
			go func() { <-done; C.mb_la_free(p) }()
		}
		if ctx.Err() == context.DeadlineExceeded {
			return fmt.Errorf("%w: the prompt timed out", ErrCanceled)
		}
		return fmt.Errorf("%w: %v", ErrCanceled, ctx.Err())
	}
}

func mapError(code, stage int, msg string) error {
	if code == 0 {
		return nil
	}
	detail := msg
	if detail == "" {
		detail = fmt.Sprintf("LAError %d", code)
	}
	if stage == 0 {
		detail = "canEvaluatePolicy: " + detail
	}
	var base error
	switch code {
	case laAuthenticationFailed, laBiometryLockout:
		base = ErrDenied
	case laUserCancel, laUserFallback, laSystemCancel, laAppCancel:
		base = ErrCanceled
	case laNotInteractive:
		base = ErrNoUI
	case laPasscodeNotSet, laBiometryNotAvailable, laBiometryNotEnrolled, laInvalidContext:
		base = ErrUnavailable
	default:
		base = ErrUnavailable
	}
	return fmt.Errorf("%w: %s", base, detail)
}
