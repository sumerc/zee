#import <Cocoa/Cocoa.h>
#import <Carbon/Carbon.h>

// Implemented in Go (capture_darwin.go).
extern void goHotkeyCaptured(int keycode, unsigned long mods);

static id _monitor = nil;
static id _resign = nil;

// startHotkeyCapture installs a passive global key-down monitor on the main
// run loop. Each key-down forwards its keycode + device-independent modifier
// flags to Go. It does not consume the event.
void startHotkeyCapture(void) {
	dispatch_async(dispatch_get_main_queue(), ^{
		if (_monitor != nil) {
			return;
		}
		_monitor = [NSEvent addGlobalMonitorForEventsMatchingMask:NSEventMaskKeyDown
			handler:^(NSEvent *e) {
				unsigned long flags = (unsigned long)([e modifierFlags] &
					NSEventModifierFlagDeviceIndependentFlagsMask);
				goHotkeyCaptured((int)[e keyCode], flags);
			}];
	});
}

// Install only in the window that opened the recorder. A click (including
// Cancel) or focus loss has the same effect as pressing Escape.
void startLocalCapture(void) {
	dispatch_async(dispatch_get_main_queue(), ^{
		NSWindow *window = NSApp.keyWindow;
		if (!window || !NSApp.active) {
			goHotkeyCaptured(kVK_Escape, 0);
			return;
		}
		_resign = [NSNotificationCenter.defaultCenter
			addObserverForName:NSWindowDidResignKeyNotification object:window queue:nil
			usingBlock:^(NSNotification *note) { goHotkeyCaptured(kVK_Escape, 0); }];
		_monitor = [NSEvent addLocalMonitorForEventsMatchingMask:
			NSEventMaskKeyDown | NSEventMaskLeftMouseDown | NSEventMaskRightMouseDown
			handler:^NSEvent *(NSEvent *event) {
				if (event.type != NSEventTypeKeyDown || NSApp.keyWindow != window) {
					goHotkeyCaptured(kVK_Escape, 0);
					return event;
				}
				if (!event.isARepeat) {
					goHotkeyCaptured(event.keyCode, event.modifierFlags);
				}
				return nil;
			}];
	});
}

void stopHotkeyCapture(void) {
	dispatch_async(dispatch_get_main_queue(), ^{
		if (_resign) {
			[NSNotificationCenter.defaultCenter removeObserver:_resign];
			_resign = nil;
		}
		if (_monitor != nil) {
			[NSEvent removeMonitor:_monitor];
			_monitor = nil;
		}
	});
}
