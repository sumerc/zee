#import <Cocoa/Cocoa.h>
#import <notify.h>

// A webview drag supplies text or a web URL. System Settings needs the actual
// bundle as a file URL. Keep the source available above the Accessibility pane.
@interface ZeeDragIcon : NSImageView <NSDraggingSource>
@end

@implementation ZeeDragIcon
- (void)mouseDown:(NSEvent *)event {}
- (void)mouseDragged:(NSEvent *)event {
    NSURL *url = NSBundle.mainBundle.bundleURL;
    NSDraggingItem *item = [[NSDraggingItem alloc] initWithPasteboardWriter:url];
    [item setDraggingFrame:self.bounds contents:self.image];
    [self beginDraggingSessionWithItems:@[item] event:event source:self];
    [item release];
}
- (NSDragOperation)draggingSession:(NSDraggingSession *)session
    sourceOperationMaskForDraggingContext:(NSDraggingContext)context {
    return NSDragOperationCopy;
}
- (void)resetCursorRects {
    [self addCursorRect:self.bounds cursor:NSCursor.openHandCursor];
}
@end

void zeeDragPanel(int show) {
    static NSPanel *panel;
    dispatch_async(dispatch_get_main_queue(), ^{
        if (!show) {
            [panel orderOut:nil];
            return;
        }
        if (!panel) {
            panel = [[NSPanel alloc] initWithContentRect:NSMakeRect(0,0,354,258)
                styleMask:NSWindowStyleMaskTitled | NSWindowStyleMaskClosable | NSWindowStyleMaskNonactivatingPanel
                backing:NSBackingStoreBuffered defer:NO];
            panel.title = @"Auto-paste";
            panel.releasedWhenClosed = NO;
            panel.hidesOnDeactivate = NO;
            panel.level = NSFloatingWindowLevel;
            panel.movableByWindowBackground = YES;
            panel.collectionBehavior = NSWindowCollectionBehaviorMoveToActiveSpace;
            NSString *name = NSBundle.mainBundle.bundleURL.lastPathComponent.stringByDeletingPathExtension;
            NSTextField *title = [NSTextField labelWithString:[NSString stringWithFormat:@"Add %@ to the list", name]];
            title.font = [NSFont boldSystemFontOfSize:17];
            title.alignment = NSTextAlignmentCenter;
            title.frame = NSMakeRect(14,218,326,24);
            [panel.contentView addSubview:title];

            ZeeDragIcon *icon = [[ZeeDragIcon alloc] initWithFrame:NSMakeRect(121,100,112,112)];
            // Launch Services can still return the previous version’s icon.
            NSString *path = [NSBundle.mainBundle pathForResource:name ofType:@"icns"];
            if (path) icon.image = [[[NSImage alloc] initWithContentsOfFile:path] autorelease];
            if (!icon.image) icon.image = [NSWorkspace.sharedWorkspace iconForFile:NSBundle.mainBundle.bundlePath];
            icon.imageScaling = NSImageScaleProportionallyUpOrDown;
            [panel.contentView addSubview:icon];
            [icon release];

            NSTextField *label = [NSTextField wrappingLabelWithString:
                [NSString stringWithFormat:@"If %@ is already listed but access still fails, select it and click − to remove it.\n\nDrag this icon into the list and turn it on, or click + and choose %@ from Applications.", name, name]];
            label.alignment = NSTextAlignmentCenter;
            label.frame = NSMakeRect(18,8,318,90);
            [panel.contentView addSubview:label];
        }
        NSRect screen = NSScreen.mainScreen.visibleFrame;
        // Keep the permissions list to the right available as a drop target.
        [panel setFrameTopLeftPoint:NSMakePoint(MAX(NSMinX(screen)+16, NSMidX(screen)-420),
                                                NSMidY(screen)+NSHeight(panel.frame)/2)];
        [panel orderFrontRegardless];
    });
}

int zeeWindowNumber(void *window) { return (int)[(NSWindow *)window windowNumber]; }

// Setup needs a Dock entry even before the status item exists.
void zeeSetupPolicy(int regular) {
    [NSApp setActivationPolicy:regular ? NSApplicationActivationPolicyRegular : NSApplicationActivationPolicyAccessory];
}

// The login preference is the sole owner of automatic startup.
void zeeDisableRelaunch(void) {
    [NSApp disableRelaunchOnLogin];
}

char *zeeTemporaryDirectory(void) {
    @autoreleasepool {
        const char *path = NSTemporaryDirectory().fileSystemRepresentation;
        return path ? strdup(path) : NULL;
    }
}

// Wails' single-instance transport sends argv and the working directory.
// Only a reopen event is needed. Darwin coalesces bursts on the main queue.
int zeeWatchReopen(const char *name) {
    int token;
    return notify_register_dispatch(name, &token, dispatch_get_main_queue(), ^(int _) {
        [NSApp.delegate applicationShouldHandleReopen:NSApp hasVisibleWindows:NO];
    });
}
