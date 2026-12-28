#import <Cocoa/Cocoa.h>
#import <Carbon/Carbon.h>

extern void zeeResumeSetup(void);

// Finder sends a reopen Apple event to an already-running menu bar app.
// Listen only while setup is paused. Leave systray's app delegate intact.
@interface ZeeSetupReopen : NSObject
@end

@implementation ZeeSetupReopen
- (void)reopen:(NSAppleEventDescriptor *)event reply:(NSAppleEventDescriptor *)reply {
    zeeResumeSetup();
}
@end

void zeeWatchReopen(int enabled) {
    static ZeeSetupReopen *handler;
    NSAppleEventManager *manager = [NSAppleEventManager sharedAppleEventManager];
    if (enabled) {
        if (!handler) handler = [[ZeeSetupReopen alloc] init];
        [manager setEventHandler:handler andSelector:@selector(reopen:reply:)
                   forEventClass:kCoreEventClass andEventID:kAEReopenApplication];
    } else {
        [manager removeEventHandlerForEventClass:kCoreEventClass andEventID:kAEReopenApplication];
    }
}
