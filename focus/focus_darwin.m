#import <AppKit/AppKit.h>
#include <stdlib.h>
#include <string.h>

// zeeFrontmost sets *name and *bundleID to malloc'd copies (NULL when unset);
// the caller frees them.
void zeeFrontmost(char **name, char **bundleID) {
	@autoreleasepool {
		NSRunningApplication *app = NSWorkspace.sharedWorkspace.frontmostApplication;
		const char *n = app.localizedName.UTF8String;
		const char *b = app.bundleIdentifier.UTF8String;
		*name = n ? strdup(n) : NULL;
		*bundleID = b ? strdup(b) : NULL;
	}
}
