#import "GPSDROrigin.h"
#import <AppKit/AppKit.h>
#import <CoreLocation/CoreLocation.h>
#import <WebKit/WebKit.h>
#import <CommonCrypto/CommonDigest.h>
#import <arpa/inet.h>
#import <netinet/in.h>
#import <sys/socket.h>
#import <sys/stat.h>
#import <unistd.h>

@interface GPSDRAppDelegate : NSObject <NSApplicationDelegate, NSWindowDelegate, WKNavigationDelegate, WKUIDelegate, WKScriptMessageHandler, CLLocationManagerDelegate>
@property(nonatomic, strong) NSWindow *window;
@property(nonatomic, strong) WKWebView *webView;
@property(nonatomic, strong) NSTask *serverProcess;
@property(nonatomic, strong) NSFileHandle *serverLogHandle;
@property(nonatomic) NSInteger serverPort;
@property(nonatomic, copy) NSString *serverToken;
@property(nonatomic, strong) CLLocationManager *locationManager;
@property(nonatomic) BOOL locationRequestPending;
@property(nonatomic, strong) id sleepActivity;
@property(nonatomic, copy) NSString *updateVersion;
@property(nonatomic, copy) NSString *updateDownloadURL;
@property(nonatomic, copy) NSString *updateArtifactName;
@property(nonatomic, copy) NSString *updateChecksumsURL;
@property(nonatomic) BOOL updateBusy;
@property(nonatomic, copy) NSString *updateReleaseURL;
@property(nonatomic) BOOL clientMode;
@property(nonatomic, copy) NSString *clientURLString;
@property(nonatomic, strong) NSTextField *clientURLField;
@property(nonatomic, strong) NSPopUpButton *clientSavedHosts;
@end

@implementation GPSDRAppDelegate

- (instancetype)init {
    self = [super init];
    if (self) {
        _serverPort = 8073;
        _serverToken = [[[NSUUID UUID] UUIDString] stringByReplacingOccurrencesOfString:@"-" withString:@""];
        _locationManager = [[CLLocationManager alloc] init];
        _locationManager.delegate = self;
        _locationManager.desiredAccuracy = kCLLocationAccuracyHundredMeters;
    }
    return self;
}

- (void)applicationDidFinishLaunching:(NSNotification *)notification {
    [NSApp setActivationPolicy:NSApplicationActivationPolicyRegular];
    NSUserDefaults *defaults = NSUserDefaults.standardUserDefaults;
    self.clientMode = ((NSEvent.modifierFlags & NSEventModifierFlagOption) != 0) || [defaults boolForKey:@"GPSDRClientConnectionFailed"];
    self.clientURLString = [defaults stringForKey:@"GPSDRLastClientURL"];
    if (!self.clientMode) self.sleepActivity = [NSProcessInfo.processInfo beginActivityWithOptions:NSActivityIdleSystemSleepDisabled reason:@"GP-SDR is monitoring radio activity."];
    [self buildMenus];
    [self buildWindow];
    if ([NSFileManager.defaultManager isExecutableFileAtPath:[self updateHelper]]) {
        NSString *failure = nil;
        NSData *result = nil;
        if (![self runUpdateHelper:@[@"recover",@"--journal",[self updateJournal]] output:&result error:&failure]) { [self showFailure:failure ?: @"Update recovery requires attention."]; return; }
        NSDictionary *recovery = [NSJSONSerialization JSONObjectWithData:result options:0 error:nil];
        if (![recovery isKindOfClass:NSDictionary.class]) { [self showFailure:@"Update recovery result is invalid."]; return; }
        if ([recovery[@"restored"] boolValue]) { NSTask *relaunch = [NSTask new]; relaunch.executableURL = [NSURL fileURLWithPath:@"/usr/bin/open"]; relaunch.arguments = @[@"-n",NSBundle.mainBundle.bundlePath]; [relaunch launchAndReturnError:nil]; [NSApp terminate:nil]; return; }
    }
    NSString *nativeVersion = [self nativeReleaseVersion];
    unsigned long long nativeSequence = [[NSBundle.mainBundle objectForInfoDictionaryKey:@"GPSDRReleaseSequence"] unsignedLongLongValue];
    if (nativeSequence > [[defaults objectForKey:@"GPSDRAcceptedUpdateSequence"] unsignedLongLongValue]) { [defaults setObject:@(nativeSequence) forKey:@"GPSDRAcceptedUpdateSequence"]; [defaults setObject:nativeVersion forKey:@"GPSDRAcceptedUpdateVersion"]; }

    if (self.clientMode) [self showClientChooser];
    else {
        self.serverPort = [self availableLoopbackPort];
        [self startBundledServer];
        [self loadConsoleWithAttempt:0];
    }
    [NSApp activateIgnoringOtherApps:YES];
}

- (void)applicationWillTerminate:(NSNotification *)notification {
    if (self.serverProcess.running) {
        [self.serverProcess terminate];
        [self.serverProcess waitUntilExit];
    }
    [self.serverLogHandle closeFile];
    if (self.sleepActivity) {
        [NSProcessInfo.processInfo endActivity:self.sleepActivity];
        self.sleepActivity = nil;
    }
}

- (void)windowWillClose:(NSNotification *)notification { [NSApp terminate:nil]; }
- (BOOL)applicationShouldTerminateAfterLastWindowClosed:(NSApplication *)sender { return YES; }

- (void)buildMenus {
    NSMenu *main = [[NSMenu alloc] init];
    NSMenuItem *applicationItem = [[NSMenuItem alloc] init];
    NSMenu *applicationMenu = [[NSMenu alloc] init];
    [applicationMenu addItemWithTitle:@"About GP-SDR" action:@selector(orderFrontStandardAboutPanel:) keyEquivalent:@""];
    [applicationMenu addItem:[NSMenuItem separatorItem]];
    [applicationMenu addItemWithTitle:@"Quit GP-SDR" action:@selector(terminate:) keyEquivalent:@"q"];
    applicationItem.submenu = applicationMenu;
    [main addItem:applicationItem];

    NSMenuItem *viewItem = [[NSMenuItem alloc] init];
    viewItem.title = @"View";
    NSMenu *viewMenu = [[NSMenu alloc] initWithTitle:@"View"];
    NSArray<NSArray *> *views = @[
        @[@"Live", @"1", NSStringFromSelector(@selector(showLive))],
        @[@"Tuner", @"2", NSStringFromSelector(@selector(showTuner))],
        @[@"Activity", @"3", NSStringFromSelector(@selector(showActivity))],
        @[@"Mapper", @"4", NSStringFromSelector(@selector(showMapper))],
        @[@"Profiles", @"5", NSStringFromSelector(@selector(showProfiles))],
        @[@"Decoders", @"6", NSStringFromSelector(@selector(showDecoders))],
        @[@"Hardware", @"7", NSStringFromSelector(@selector(showHardware))],
        @[@"Settings", @"8", NSStringFromSelector(@selector(showSettings))]
    ];
    for (NSArray *entry in views) {
        [viewMenu addItemWithTitle:entry[0] action:NSSelectorFromString(entry[2]) keyEquivalent:entry[1]];
    }
    [viewMenu addItem:[NSMenuItem separatorItem]];
    [viewMenu addItemWithTitle:@"Reload Interface" action:@selector(reloadInterface) keyEquivalent:@"r"];
    viewItem.submenu = viewMenu;
    [main addItem:viewItem];

    NSMenuItem *windowItem = [[NSMenuItem alloc] init];
    windowItem.title = @"Window";
    NSMenu *windowMenu = [[NSMenu alloc] initWithTitle:@"Window"];
    [windowMenu addItemWithTitle:@"Minimize" action:@selector(performMiniaturize:) keyEquivalent:@"m"];
    [windowMenu addItemWithTitle:@"Zoom" action:@selector(performZoom:) keyEquivalent:@""];
    windowItem.submenu = windowMenu;
    [main addItem:windowItem];
    NSApp.mainMenu = main;
}

- (void)buildWindow {
    WKWebViewConfiguration *configuration = [[WKWebViewConfiguration alloc] init];
    configuration.websiteDataStore = WKWebsiteDataStore.defaultDataStore;
    [configuration.userContentController addScriptMessageHandler:self name:@"gpsdrNative"];
    NSString *capabilitySource = self.clientMode ? @"window.gpsdrNativeCapabilities=['location'];" : @"window.gpsdrNativeCapabilities=['location','localDatabaseFolder'];";
    if ([self updatePolicyArguments:@"probe" artifact:@"probe"]) capabilitySource = [capabilitySource stringByAppendingString:@"window.gpsdrNativeCapabilities.push('appUpdater');"];
    WKUserScript *capabilities = [[WKUserScript alloc]
        initWithSource:capabilitySource
        injectionTime:WKUserScriptInjectionTimeAtDocumentStart
        forMainFrameOnly:YES];
    [configuration.userContentController addUserScript:capabilities];
    configuration.mediaTypesRequiringUserActionForPlayback = WKAudiovisualMediaTypeNone;
    configuration.allowsAirPlayForMediaPlayback = YES;
    self.webView = [[WKWebView alloc] initWithFrame:NSZeroRect configuration:configuration];
    self.webView.navigationDelegate = self;
    self.webView.UIDelegate = self;
    [self.webView setValue:@NO forKey:@"drawsBackground"];

    NSWindowStyleMask style = NSWindowStyleMaskTitled | NSWindowStyleMaskClosable |
        NSWindowStyleMaskMiniaturizable | NSWindowStyleMaskResizable;
    self.window = [[NSWindow alloc] initWithContentRect:NSMakeRect(0, 0, 1240, 820)
        styleMask:style backing:NSBackingStoreBuffered defer:NO];
    self.window.title = self.clientMode ? @"GP-SDR Client" : @"GP-SDR";
    self.window.titlebarAppearsTransparent = NO;
    self.window.titleVisibility = NSWindowTitleVisible;
    self.window.backgroundColor = [NSColor colorWithRed:0.043 green:0.051 blue:0.063 alpha:1];
    self.window.minSize = NSMakeSize(880, 620);
    self.window.contentView = self.webView;
    self.window.delegate = self;
    [self.window center];
    [self.window makeKeyAndOrderFront:nil];
}

- (void)webView:(WKWebView *)webView
    runOpenPanelWithParameters:(WKOpenPanelParameters *)parameters
    initiatedByFrame:(WKFrameInfo *)frame
    completionHandler:(void (^)(NSArray<NSURL *> * _Nullable URLs))completionHandler {
    NSOpenPanel *panel = [[NSOpenPanel alloc] init];
    panel.canChooseDirectories = parameters.allowsDirectories;
    panel.canChooseFiles = YES;
    panel.allowsMultipleSelection = parameters.allowsMultipleSelection;
    [panel beginSheetModalForWindow:self.window completionHandler:^(NSModalResponse response) {
        completionHandler(response == NSModalResponseOK ? panel.URLs : nil);
    }];
}

- (void)startBundledServer {
    NSString *override = NSProcessInfo.processInfo.environment[@"GPSDR_SERVER"];
    NSString *bundled = [[NSBundle.mainBundle.resourceURL URLByAppendingPathComponent:@"bin/gpsdr-server"] path];
    NSString *executable = override ?: bundled;
    if (![NSFileManager.defaultManager isExecutableFileAtPath:executable]) {
        [self showFailure:@"The receiver service is missing from this application bundle."];
        return;
    }

    NSTask *process = [[NSTask alloc] init];
    process.executableURL = [NSURL fileURLWithPath:executable];
    process.arguments = @[@"-listen", @"0.0.0.0", @"-port", [NSString stringWithFormat:@"%ld", (long)self.serverPort], @"-token", self.serverToken];
    NSMutableDictionary *environment = [NSProcessInfo.processInfo.environment mutableCopy];
    NSString *helperDirectory = [[NSBundle.mainBundle.resourceURL URLByAppendingPathComponent:@"bin"] path];
    if (helperDirectory) environment[@"GPSDR_HELPERS"] = helperDirectory;
    process.environment = environment;
    process.standardInput = NSFileHandle.fileHandleWithNullDevice;

    NSURL *logDirectory = [[NSFileManager.defaultManager URLsForDirectory:NSApplicationSupportDirectory inDomains:NSUserDomainMask].firstObject URLByAppendingPathComponent:@"GP-SDR" isDirectory:YES];
    [NSFileManager.defaultManager createDirectoryAtURL:logDirectory withIntermediateDirectories:YES attributes:nil error:nil];
    NSString *logPath = [[logDirectory URLByAppendingPathComponent:@"server.log"] path];
    if (![NSFileManager.defaultManager fileExistsAtPath:logPath]) {
        [NSFileManager.defaultManager createFileAtPath:logPath contents:nil attributes:nil];
    }
    self.serverLogHandle = [NSFileHandle fileHandleForWritingAtPath:logPath];
    [self.serverLogHandle seekToEndOfFile];
    process.standardOutput = self.serverLogHandle;
    process.standardError = self.serverLogHandle;

    NSError *error = nil;
    if ([process launchAndReturnError:&error]) {
        self.serverProcess = process;
    } else {
        [self showFailure:[NSString stringWithFormat:@"The receiver service could not start: %@", error.localizedDescription]];
    }
}

- (NSInteger)availableLoopbackPort {
    int descriptor = socket(AF_INET, SOCK_STREAM, 0);
    if (descriptor < 0) return 8073;
    struct sockaddr_in address = {0};
    address.sin_len = sizeof(address);
    address.sin_family = AF_INET;
    address.sin_port = 0;
    address.sin_addr.s_addr = inet_addr("127.0.0.1");
    if (bind(descriptor, (struct sockaddr *)&address, sizeof(address)) != 0) { close(descriptor); return 8073; }
    socklen_t length = sizeof(address);
    if (getsockname(descriptor, (struct sockaddr *)&address, &length) != 0) { close(descriptor); return 8073; }
    close(descriptor);
    return ntohs(address.sin_port);
}

- (void)loadConsoleWithAttempt:(NSInteger)attempt {
    NSURL *url = self.clientMode ? [NSURL URLWithString:self.clientURLString] : [NSURL URLWithString:[NSString stringWithFormat:@"http://127.0.0.1:%ld/?token=%@", (long)self.serverPort, self.serverToken]];
    if (!url.host.length || !([@[ @"http", @"https" ] containsObject:url.scheme.lowercaseString])) {
        [self showFailure:@"Enter a valid HTTP or HTTPS GP-SDR host URL."];
        return;
    }
    [[[NSURLSession sharedSession] dataTaskWithURL:url completionHandler:^(NSData *data, NSURLResponse *response, NSError *error) {
        (void)data;
        (void)error;
        BOOL ready = [(NSHTTPURLResponse *)response statusCode] == 200;
        dispatch_async(dispatch_get_main_queue(), ^{
            if (ready) {
                if (self.clientMode) {
                    [self.webView loadRequest:[NSURLRequest requestWithURL:url]];
                } else {
                    NSURL *security = [[NSFileManager.defaultManager URLsForDirectory:NSApplicationSupportDirectory inDomains:NSUserDomainMask].firstObject URLByAppendingPathComponent:@"GP-SDR/Security" isDirectory:YES];
                    NSURL *bootstrap = [security URLByAppendingPathComponent:@"bootstrap.html"];
                    [self.webView loadFileURL:bootstrap allowingReadAccessToURL:security];
                }
            } else if (attempt < (self.clientMode ? 8 : 120)) {
                NSTimeInterval delay = self.clientMode ? 0.75 : 0.25;
                dispatch_after(dispatch_time(DISPATCH_TIME_NOW, (int64_t)(delay * NSEC_PER_SEC)), dispatch_get_main_queue(), ^{ [self loadConsoleWithAttempt:attempt + 1]; });
            } else {
                if (self.clientMode) [NSUserDefaults.standardUserDefaults setBool:YES forKey:@"GPSDRClientConnectionFailed"];
                [self showFailure:self.clientMode ? @"GP-SDR could not connect to that host." : @"GP-SDR could not connect to its local receiver service."];
            }
        });
    }] resume];
}

- (void)showFailure:(NSString *)message {
    NSString *action = self.clientMode ? @"chooseClientHost" : @"retryInterface";
    NSString *label = self.clientMode ? @"Choose another host" : @"Retry";
    NSString *html = [NSString stringWithFormat:@"<html><body style='margin:0;background:#0b0d10;color:#edf1f5;font:14px -apple-system;display:grid;place-items:center;height:100vh'><div style='max-width:430px;text-align:center'><h2>GP-SDR</h2><p style='color:#87909c;line-height:1.5'>%@</p><button onclick=\"window.webkit.messageHandlers.gpsdrNative.postMessage({action:'%@'})\" style='margin-top:12px;padding:9px 16px;border:1px solid #2c3540;border-radius:7px;background:#151a20;color:#edf1f5;font:600 13px -apple-system;cursor:pointer'>%@</button></div></body></html>", message, action, label];
    [self.webView loadHTMLString:html baseURL:nil];
}

- (void)showClientChooser {
    NSAlert *alert = [[NSAlert alloc] init];
    alert.messageText = @"Connect to GP-SDR host";
    alert.informativeText = @"Choose a saved host or enter the full URL of a GP-SDR server. Include its access token in the URL when required.";
    [alert addButtonWithTitle:@"Connect"];
    [alert addButtonWithTitle:@"Use local GP-SDR"];
    [alert addButtonWithTitle:@"Cancel"];
    NSView *accessory = [[NSView alloc] initWithFrame:NSMakeRect(0, 0, 430, 80)];
    self.clientURLField = [NSTextField textFieldWithString:self.clientURLString ?: @""];
    self.clientURLField.placeholderString = @"https://radio.example:8073/?token=…";
    self.clientURLField.frame = NSMakeRect(0, 48, 430, 24);
    self.clientSavedHosts = [[NSPopUpButton alloc] initWithFrame:NSMakeRect(0, 12, 300, 24) pullsDown:NO];
    [self.clientSavedHosts addItemWithTitle:@"Saved hosts…"];
    NSArray *hosts = [NSUserDefaults.standardUserDefaults arrayForKey:@"GPSDRSavedClientHosts"];
    for (NSString *host in hosts) if ([host isKindOfClass:NSString.class] && host.length) [self.clientSavedHosts addItemWithTitle:host];
    NSButton *save = [NSButton checkboxWithTitle:@"Save this host" target:nil action:nil];
    save.frame = NSMakeRect(310, 12, 120, 24);
    [accessory addSubview:self.clientURLField]; [accessory addSubview:self.clientSavedHosts]; [accessory addSubview:save];
    alert.accessoryView = accessory;
    [self.clientURLField becomeFirstResponder];
    NSModalResponse response = [alert runModal];
    if (response == NSAlertFirstButtonReturn) {
        NSString *value = self.clientURLField.stringValue;
        value = [value stringByTrimmingCharactersInSet:NSCharacterSet.whitespaceAndNewlineCharacterSet];
        if (self.clientSavedHosts.indexOfSelectedItem > 0) value = self.clientSavedHosts.titleOfSelectedItem;
        NSURL *url = [NSURL URLWithString:value];
        if (!url.host.length || !([@[ @"http", @"https" ] containsObject:url.scheme.lowercaseString])) {
            [self showFailure:@"Enter a valid HTTP or HTTPS GP-SDR host URL."];
            return;
        }
        self.clientURLString = value;
        NSUserDefaults *defaults = NSUserDefaults.standardUserDefaults;
        [defaults setObject:value forKey:@"GPSDRLastClientURL"];
        [defaults setBool:YES forKey:@"GPSDRClientConnectionFailed"];
        if (save.state == NSControlStateValueOn) {
            NSMutableArray *updated = [[defaults arrayForKey:@"GPSDRSavedClientHosts"] mutableCopy] ?: [NSMutableArray array];
            [updated removeObject:value]; [updated insertObject:value atIndex:0];
            if (updated.count > 8) [updated removeObjectsInRange:NSMakeRange(8, updated.count - 8)];
            [defaults setObject:updated forKey:@"GPSDRSavedClientHosts"];
        }
        [self loadConsoleWithAttempt:0];
    } else if (response == NSAlertSecondButtonReturn) {
        [self switchToLocalMode];
    } else {
        [NSApp terminate:nil];
    }
}

- (void)switchToLocalMode {
    self.clientMode = NO;
    self.window.title = @"GP-SDR";
    [NSUserDefaults.standardUserDefaults setBool:NO forKey:@"GPSDRClientConnectionFailed"];
    self.sleepActivity = [NSProcessInfo.processInfo beginActivityWithOptions:NSActivityIdleSystemSleepDisabled reason:@"GP-SDR is monitoring radio activity."];
    self.serverPort = [self availableLoopbackPort];
    [self startBundledServer];
    [self loadConsoleWithAttempt:0];
}

- (void)showView:(NSString *)view { [self.webView evaluateJavaScript:[NSString stringWithFormat:@"setView('%@')", view] completionHandler:nil]; }
- (void)showLive { [self showView:@"live"]; }
- (void)showTuner { [self showView:@"tuner"]; }
- (void)showActivity { [self showView:@"activity"]; }
- (void)showMapper { [self showView:@"mapper"]; }
- (void)showProfiles { [self showView:@"profiles"]; }
- (void)showDecoders { [self showView:@"decoders"]; }
- (void)showHardware { [self showView:@"hardware"]; }
- (void)showSettings { [self showView:@"settings"]; }
- (void)reloadInterface { [self loadConsoleWithAttempt:0]; }

- (void)userContentController:(WKUserContentController *)userContentController didReceiveScriptMessage:(WKScriptMessage *)message {
    if (![message.name isEqualToString:@"gpsdrNative"] || ![message.body isKindOfClass:NSDictionary.class]) return;
    NSString *action = [(NSDictionary *)message.body objectForKey:@"action"];
    if (![action isKindOfClass:NSString.class]) return;
    BOOL trusted = GPSDRTrustedBridge(message.frameInfo.request.URL, [self configuredConsoleURL], message.frameInfo.mainFrame);
    BOOL errorPage = message.frameInfo.mainFrame && [message.frameInfo.request.URL.absoluteString isEqualToString:@"about:blank"];
    if (!trusted && !(errorPage && ([action isEqualToString:@"retryInterface"] || [action isEqualToString:@"chooseClientHost"]))) return;
    if (self.clientMode && ([action isEqualToString:@"chooseLocalDatabaseFolder"] || [action isEqualToString:@"checkForUpdates"] || [action isEqualToString:@"installUpdate"])) return;

    if ([action isEqualToString:@"chooseLocalDatabaseFolder"]) [self chooseLocalDatabaseFolder];
    else if ([action isEqualToString:@"requestLocation"]) [self requestCurrentLocation];
    else if ([action isEqualToString:@"openLocationSettings"]) [self openLocationSettings];
    else if ([action isEqualToString:@"checkForUpdates"]) [self checkForUpdates:[(NSDictionary *)message.body objectForKey:@"currentVersion"]];
    else if ([action isEqualToString:@"installUpdate"]) [self installAvailableUpdate];
    else if ([action isEqualToString:@"retryInterface"]) [self loadConsoleWithAttempt:0];
    else if ([action isEqualToString:@"chooseClientHost"]) [self showClientChooser];
}

- (void)sendUpdateResult:(NSDictionary *)result {
    NSData *data = [NSJSONSerialization dataWithJSONObject:result options:0 error:nil];
    NSString *json = [[NSString alloc] initWithData:data encoding:NSUTF8StringEncoding];
    dispatch_async(dispatch_get_main_queue(), ^{
        [self.webView evaluateJavaScript:[NSString stringWithFormat:@"window.gpsdrNativeUpdateResult(%@)", json] completionHandler:nil];
    });
}

- (NSString *)nativeReleaseVersion {
    return [NSBundle.mainBundle objectForInfoDictionaryKey:@"GPSDRReleaseVersion"] ?: [NSBundle.mainBundle objectForInfoDictionaryKey:@"CFBundleShortVersionString"] ?: @"";
}
- (NSString *)updateHelper { return [NSBundle.mainBundle.resourcePath stringByAppendingPathComponent:@"bin/gpsdr-update"]; }
- (NSString *)updateJournal {
    NSString *root = [[[NSFileManager.defaultManager URLsForDirectory:NSApplicationSupportDirectory inDomains:NSUserDomainMask].firstObject URLByAppendingPathComponent:@"GP-SDR/Updates" isDirectory:YES] path];
    [NSFileManager.defaultManager createDirectoryAtPath:root withIntermediateDirectories:YES attributes:@{NSFilePosixPermissions:@0700} error:nil];
    return [root stringByAppendingPathComponent:@"install-state.json"];
}
- (NSArray<NSString *> *)updatePolicyArguments:(NSString *)version artifact:(NSString *)artifact {
    NSString *key = [NSBundle.mainBundle objectForInfoDictionaryKey:@"GPSDRUpdatePublicKey"];
    NSString *publisher = [NSBundle.mainBundle objectForInfoDictionaryKey:@"GPSDRUpdatePublisher"];
    if (self.clientMode || !key.length || !publisher.length || ![NSFileManager.defaultManager isExecutableFileAtPath:[self updateHelper]]) return nil;
    // The signed native bundle is version authority. Web messages are not.
    NSUserDefaults *defaults = NSUserDefaults.standardUserDefaults;
    unsigned long long bundled = [[NSBundle.mainBundle objectForInfoDictionaryKey:@"GPSDRReleaseSequence"] unsignedLongLongValue];
    unsigned long long accepted = [[defaults objectForKey:@"GPSDRAcceptedUpdateSequence"] unsignedLongLongValue];
    return @[@"--key",key,@"--publisher",publisher,@"--current-version",[self nativeReleaseVersion],@"--floor",[defaults stringForKey:@"GPSDRAcceptedUpdateVersion"] ?: @"",@"--minimum-sequence",[NSString stringWithFormat:@"%llu",MAX(bundled,accepted)],@"--version",version,@"--artifact",artifact];
}
- (BOOL)runUpdateHelper:(NSArray<NSString *> *)arguments error:(NSString **)error {
    return [self runUpdateHelper:arguments output:nil error:error];
}
- (BOOL)runUpdateHelper:(NSArray<NSString *> *)arguments output:(NSData **)result error:(NSString **)error {
    NSTask *task = [NSTask new]; task.executableURL = [NSURL fileURLWithPath:[self updateHelper]]; task.arguments = arguments;
    NSPipe *pipe = [NSPipe pipe]; task.standardOutput = pipe; task.standardError = pipe;
    NSError *launchError = nil;
    if (![task launchAndReturnError:&launchError]) { if (error) *error = launchError.localizedDescription; return NO; }
    NSData *output = [pipe.fileHandleForReading readDataToEndOfFile]; [task waitUntilExit];
    if (task.terminationStatus != 0) { if (error) *error = [[NSString alloc] initWithData:output encoding:NSUTF8StringEncoding] ?: @"Update verification failed."; return NO; }
    if (result) *result = output;
    return YES;
}
- (void)updateFailed:(NSString *)message {
    dispatch_async(dispatch_get_main_queue(), ^{ self.updateBusy = NO; self.updateVersion = nil; self.updateDownloadURL = nil; self.updateChecksumsURL = nil; [self sendUpdateResult:@{@"state":@"error",@"message":message ?: @"Update failed; the previous application is preserved."}]; });
}
- (void)checkForUpdates:(NSString *)webVersion {
    (void)webVersion;
    if (self.updateBusy) { [self sendUpdateResult:@{@"state":@"checking",@"message":@"An update check or install is already in progress."}]; return; }
    self.updateVersion = nil; self.updateDownloadURL = nil; self.updateChecksumsURL = nil; self.updateArtifactName = nil;
    NSArray *policy = [self updatePolicyArguments:@"" artifact:@""];
    if (!policy) { [self updateFailed:@"Automatic updates are unavailable until the release manifest key and publisher are configured. Use a verified manual package."]; return; }
    self.updateBusy = YES;
    [self sendUpdateResult:@{@"state":@"checking",@"message":@"Checking authenticated release metadata…"}];
    dispatch_async(dispatch_get_global_queue(QOS_CLASS_UTILITY,0), ^{
        NSString *failure = nil; NSData *output = nil;
        if (![self runUpdateHelper:[@[@"check"] arrayByAddingObjectsFromArray:policy] output:&output error:&failure]) { [self updateFailed:failure]; return; }
        NSDictionary *candidate = [NSJSONSerialization JSONObjectWithData:output options:0 error:nil];
        if (![candidate isKindOfClass:NSDictionary.class]) { [self updateFailed:@"Authenticated release result is invalid."]; return; }
        NSDictionary *manifest = candidate[@"manifest"], *artifact = candidate[@"artifact"];
        if (![candidate isKindOfClass:NSDictionary.class] || ![manifest isKindOfClass:NSDictionary.class] || ![artifact isKindOfClass:NSDictionary.class] || ![manifest[@"version"] isKindOfClass:NSString.class] || ![artifact[@"name"] isKindOfClass:NSString.class] || ![candidate[@"manifestURL"] isKindOfClass:NSString.class] || ![candidate[@"archiveURL"] isKindOfClass:NSString.class]) { [self updateFailed:@"Authenticated release result is invalid."]; return; }
        dispatch_async(dispatch_get_main_queue(), ^{
            self.updateBusy = NO; self.updateVersion = manifest[@"version"]; self.updateArtifactName = artifact[@"name"]; self.updateDownloadURL = candidate[@"archiveURL"]; self.updateChecksumsURL = candidate[@"manifestURL"]; self.updateReleaseURL = candidate[@"releaseURL"];
            [self sendUpdateResult:@{@"state":@"available",@"version":self.updateVersion,@"message":@"Authenticated update available.",@"releaseURL":self.updateReleaseURL ?: @""}];
        });
    });
}

- (BOOL)version:(NSString *)candidate isNewerThan:(NSString *)current {
    if (!candidate.length || !current.length) return !current.length;
    NSArray<NSString *> *(^parts)(NSString *) = ^NSArray<NSString *> *(NSString *value) {
        NSString *clean = [[value hasPrefix:@"v"] ? [value substringFromIndex:1] : value lowercaseString];
        return [clean componentsSeparatedByString:@"-"];
    };
    NSArray *left = parts(candidate), *right = parts(current);
    NSArray *leftNumbers = [left[0] componentsSeparatedByString:@"."];
    NSArray *rightNumbers = [right[0] componentsSeparatedByString:@"."];
    for (NSInteger index = 0; index < 3; index++) {
        NSInteger a = index < leftNumbers.count ? [leftNumbers[index] integerValue] : 0;
        NSInteger b = index < rightNumbers.count ? [rightNumbers[index] integerValue] : 0;
        if (a != b) return a > b;
    }
    NSInteger leftRC = left.count == 1 ? NSIntegerMax : [[[left[1] stringByReplacingOccurrencesOfString:@"rc" withString:@""] componentsSeparatedByString:@"."][0] integerValue];
    NSInteger rightRC = right.count == 1 ? NSIntegerMax : [[[right[1] stringByReplacingOccurrencesOfString:@"rc" withString:@""] componentsSeparatedByString:@"."][0] integerValue];
    return leftRC > rightRC;
}

- (NSString *)sha256ForFile:(NSString *)path {
    NSFileHandle *file = [NSFileHandle fileHandleForReadingAtPath:path];
    if (!file) return nil;
    CC_SHA256_CTX context; CC_SHA256_Init(&context);
    while (true) {
        NSData *chunk = [file readDataOfLength:1024 * 1024];
        if (!chunk.length) break;
        CC_SHA256_Update(&context, chunk.bytes, (CC_LONG)chunk.length);
    }
    [file closeFile];
    unsigned char digest[CC_SHA256_DIGEST_LENGTH]; CC_SHA256_Final(digest, &context);
    NSMutableString *result = [NSMutableString stringWithCapacity:CC_SHA256_DIGEST_LENGTH * 2];
    for (NSInteger index = 0; index < CC_SHA256_DIGEST_LENGTH; index++) [result appendFormat:@"%02x", digest[index]];
    return result;
}

- (void)installAvailableUpdate {
    if (self.clientMode || self.updateBusy || !self.updateVersion.length || !self.updateArtifactName.length || !self.updateDownloadURL.length || !self.updateChecksumsURL.length) { [self sendUpdateResult:@{@"state":@"error",@"message":@"Check for an authenticated update before installing."}]; return; }
    NSString *version = self.updateVersion, *download = self.updateDownloadURL, *manifestURL = self.updateChecksumsURL;
    NSArray *policy = [self updatePolicyArguments:version artifact:self.updateArtifactName];
    if (!policy) { [self updateFailed:@"Trusted publisher policy is unavailable."]; return; }
    NSString *current = NSBundle.mainBundle.bundlePath;
    if (![NSFileManager.defaultManager isWritableFileAtPath:current.stringByDeletingLastPathComponent]) { [self updateFailed:@"Move GP-SDR to a writable Applications folder before updating."]; return; }
    self.updateBusy = YES; self.updateVersion = nil;
    NSString *root = [NSTemporaryDirectory() stringByAppendingPathComponent:[@"GP-SDR-update-" stringByAppendingString:NSUUID.UUID.UUIDString]];
    NSError *directoryError = nil;
    if (![NSFileManager.defaultManager createDirectoryAtPath:root withIntermediateDirectories:NO attributes:@{NSFilePosixPermissions:@0700} error:&directoryError]) { [self updateFailed:directoryError.localizedDescription]; return; }
    NSString *manifestPath = [root stringByAppendingPathComponent:@"release-manifest.json"], *archivePath = [root stringByAppendingPathComponent:@"package.zip"];
    [self sendUpdateResult:@{@"state":@"downloading",@"message":@"Authenticating the manifest and downloading the bounded package…"}];
    dispatch_async(dispatch_get_global_queue(QOS_CLASS_UTILITY,0), ^{
        NSArray *prepare = [@[@"prepare-url",@"--manifest-url",manifestURL,@"--archive-url",download,@"--directory",root] arrayByAddingObjectsFromArray:policy]; NSString *failure = nil;
        if (![self runUpdateHelper:prepare error:&failure]) { [NSFileManager.defaultManager removeItemAtPath:root error:nil]; [self updateFailed:failure]; return; }
        NSArray *base = [@[@"--manifest",manifestPath,@"--archive",archivePath] arrayByAddingObjectsFromArray:policy];
        NSTask *installer = [NSTask new]; installer.executableURL = [NSURL fileURLWithPath:[self updateHelper]];
        installer.arguments = [[@[@"install"] arrayByAddingObjectsFromArray:base] arrayByAddingObjectsFromArray:@[@"--target",current,@"--journal",[self updateJournal],@"--wait-pid",[NSString stringWithFormat:@"%d",getpid()]]];
        installer.standardOutput = [NSFileHandle fileHandleWithNullDevice]; installer.standardError = [NSFileHandle fileHandleWithNullDevice];
        NSError *launchError = nil; if (![installer launchAndReturnError:&launchError]) { [NSFileManager.defaultManager removeItemAtPath:root error:nil]; [self updateFailed:launchError.localizedDescription]; return; }
        [self sendUpdateResult:@{@"state":@"installing",@"message":@"Publisher and version verified. Restarting with the previous application retained…"}];
        dispatch_async(dispatch_get_main_queue(), ^{ [NSApp terminate:nil]; });
    });
}

- (void)chooseLocalDatabaseFolder {
    NSOpenPanel *panel = [NSOpenPanel openPanel];
    panel.title = @"Choose Local Radio Database Folder";
    panel.prompt = @"Choose";
    panel.canChooseDirectories = YES;
    panel.canChooseFiles = NO;
    panel.allowsMultipleSelection = NO;
    panel.canCreateDirectories = YES;
    if ([panel runModal] != NSModalResponseOK || !panel.URL.path) return;
    NSData *data = [NSJSONSerialization dataWithJSONObject:panel.URL.path options:NSJSONWritingFragmentsAllowed error:nil];
    NSString *json = [[NSString alloc] initWithData:data encoding:NSUTF8StringEncoding];
    [self.webView evaluateJavaScript:[NSString stringWithFormat:@"window.setLocalDatabaseFolder(%@)", json] completionHandler:nil];
}

- (void)requestCurrentLocation {
    if (![CLLocationManager locationServicesEnabled]) {
        [self sendLocationResult:@{@"status": @"error", @"message": @"Location Services are off. Enable them in System Settings.", @"settings": @YES}];
        return;
    }
    switch (self.locationManager.authorizationStatus) {
        case kCLAuthorizationStatusNotDetermined:
            self.locationRequestPending = YES;
            [self.locationManager requestWhenInUseAuthorization];
            break;
        case kCLAuthorizationStatusAuthorizedAlways:
            self.locationRequestPending = YES;
            [self.locationManager requestLocation];
            break;
        case kCLAuthorizationStatusDenied:
        case kCLAuthorizationStatusRestricted:
            [self sendLocationResult:@{@"status": @"error", @"message": @"Location access is off for GP-SDR. Enable it in System Settings > Privacy & Security > Location Services.", @"settings": @YES}];
            break;
    }
}

- (void)locationManagerDidChangeAuthorization:(CLLocationManager *)manager {
    if (!self.locationRequestPending) return;
    switch (manager.authorizationStatus) {
        case kCLAuthorizationStatusAuthorizedAlways:
            [manager requestLocation];
            break;
        case kCLAuthorizationStatusDenied:
        case kCLAuthorizationStatusRestricted:
            self.locationRequestPending = NO;
            [self sendLocationResult:@{@"status": @"error", @"message": @"Location access is off for GP-SDR. Enable it in System Settings > Privacy & Security > Location Services.", @"settings": @YES}];
            break;
        default:
            break;
    }
}

- (void)locationManager:(CLLocationManager *)manager didUpdateLocations:(NSArray<CLLocation *> *)locations {
    CLLocation *location = locations.lastObject;
    if (!self.locationRequestPending || !location) return;
    self.locationRequestPending = NO;
    [self sendLocationResult:@{
        @"status": @"success",
        @"latitude": @(location.coordinate.latitude),
        @"longitude": @(location.coordinate.longitude),
        @"accuracy": @(location.horizontalAccuracy)
    }];
}

- (void)locationManager:(CLLocationManager *)manager didFailWithError:(NSError *)error {
    if (!self.locationRequestPending) return;
    self.locationRequestPending = NO;
    [self sendLocationResult:@{@"status": @"error", @"message": [NSString stringWithFormat:@"Could not read the current location: %@", error.localizedDescription]}];
}

- (void)sendLocationResult:(NSDictionary *)result {
    NSData *data = [NSJSONSerialization dataWithJSONObject:result options:0 error:nil];
    NSString *json = [[NSString alloc] initWithData:data encoding:NSUTF8StringEncoding];
    dispatch_async(dispatch_get_main_queue(), ^{
        [self.webView evaluateJavaScript:[NSString stringWithFormat:@"window.gpsdrNativeLocationResult(%@)", json] completionHandler:nil];
    });
}

- (void)openLocationSettings {
    NSURL *url = [NSURL URLWithString:@"x-apple.systempreferences:com.apple.preference.security?Privacy_LocationServices"];
    if (url) [NSWorkspace.sharedWorkspace openURL:url];
}

- (NSURL *)configuredConsoleURL {
    return self.clientMode ? [NSURL URLWithString:self.clientURLString] : [NSURL URLWithString:[NSString stringWithFormat:@"http://127.0.0.1:%ld/", (long)self.serverPort]];
}
- (NSURL *)bootstrapURL {
    return [[[[NSFileManager defaultManager] URLsForDirectory:NSApplicationSupportDirectory inDomains:NSUserDomainMask].firstObject URLByAppendingPathComponent:@"GP-SDR/Security" isDirectory:YES] URLByAppendingPathComponent:@"bootstrap.html"];
}
- (void)webView:(WKWebView *)webView decidePolicyForNavigationAction:(WKNavigationAction *)action decisionHandler:(void (^)(WKNavigationActionPolicy))decisionHandler {
    NSURL *url = action.request.URL;
    BOOL allowed = GPSDRAllowedNavigation(url, [self configuredConsoleURL], self.clientMode ? nil : [self bootstrapURL]);
    if (!allowed && action.navigationType == WKNavigationTypeLinkActivated && ([url.scheme.lowercaseString isEqualToString:@"https"] || [url.scheme.lowercaseString isEqualToString:@"http"]) && !url.user && !url.password) [NSWorkspace.sharedWorkspace openURL:url];
    decisionHandler(allowed ? WKNavigationActionPolicyAllow : WKNavigationActionPolicyCancel);
}
- (void)webView:(WKWebView *)webView decidePolicyForNavigationResponse:(WKNavigationResponse *)response decisionHandler:(void (^)(WKNavigationResponsePolicy))decisionHandler {
    decisionHandler(GPSDRAllowedNavigation(response.response.URL, [self configuredConsoleURL], self.clientMode ? nil : [self bootstrapURL]) ? WKNavigationResponsePolicyAllow : WKNavigationResponsePolicyCancel);
}

@end

int main(int argc, const char *argv[]) {
    (void)argc;
    (void)argv;
    @autoreleasepool {
        NSApplication *application = NSApplication.sharedApplication;
        GPSDRAppDelegate *delegate = [[GPSDRAppDelegate alloc] init];
        application.delegate = delegate;
        [application run];
    }
    return 0;
}
