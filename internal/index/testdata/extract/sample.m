#import "AppDelegate.h"

@interface AppDelegate ()
@property (nonatomic, strong) NSString *name;
@end

@implementation AppDelegate

- (BOOL)application:(UIApplication *)application didFinishLaunchingWithOptions:(NSDictionary *)launchOptions {
    if (launchOptions) {
        return YES;
    }
    return YES;
}

+ (instancetype)shared {
    return nil;
}

static void helper_func(int x) {
}

@end
