#import <Cocoa/Cocoa.h>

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
            panel = [[NSPanel alloc] initWithContentRect:NSMakeRect(0,0,258,152)
                styleMask:NSWindowStyleMaskTitled | NSWindowStyleMaskClosable | NSWindowStyleMaskNonactivatingPanel
                backing:NSBackingStoreBuffered defer:NO];
            panel.title = @"Auto-paste";
            panel.releasedWhenClosed = NO;
            panel.hidesOnDeactivate = NO;
            panel.level = NSFloatingWindowLevel;
            panel.movableByWindowBackground = YES;
            panel.collectionBehavior = NSWindowCollectionBehaviorMoveToActiveSpace;
            ZeeDragIcon *icon = [[ZeeDragIcon alloc] initWithFrame:NSMakeRect(95,79,68,68)];
            icon.image = [NSWorkspace.sharedWorkspace iconForFile:NSBundle.mainBundle.bundlePath];
            icon.imageScaling = NSImageScaleProportionallyUpOrDown;
            [panel.contentView addSubview:icon];
            [icon release];
            NSString *name = NSBundle.mainBundle.bundleURL.lastPathComponent.stringByDeletingPathExtension;
            NSTextField *label = [NSTextField wrappingLabelWithString:
                [NSString stringWithFormat:@"Drag this icon into the list or click + and choose %@ from Applications. Then enable it.", name]];
            label.alignment = NSTextAlignmentCenter;
            label.frame = NSMakeRect(12,6,234,66);
            [panel.contentView addSubview:label];
        }
        NSRect screen = NSScreen.mainScreen.visibleFrame;
        [panel setFrameTopLeftPoint:NSMakePoint(NSMinX(screen)+24,NSMidY(screen)+85)];
        [panel orderFrontRegardless];
    });
}
