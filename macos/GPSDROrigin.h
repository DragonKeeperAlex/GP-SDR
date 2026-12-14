#import <Foundation/Foundation.h>

static BOOL GPSDRSameOrigin(NSURL *left, NSURL *right) {
    if (!left || !right || left.user || left.password || right.user || right.password) return NO;
    NSString *scheme = left.scheme.lowercaseString;
    if (!([scheme isEqualToString:@"http"] || [scheme isEqualToString:@"https"]) || ![scheme isEqualToString:right.scheme.lowercaseString]) return NO;
    if (!left.host.length || ![left.host.lowercaseString isEqualToString:right.host.lowercaseString]) return NO;
    NSInteger defaultPort = [scheme isEqualToString:@"https"] ? 443 : 80;
    NSInteger a = left.port ? left.port.integerValue : defaultPort, b = right.port ? right.port.integerValue : defaultPort;
    return a > 0 && a <= 65535 && b > 0 && b <= 65535 && a == b;
}
static BOOL GPSDRAllowedNavigation(NSURL *url, NSURL *configured, NSURL *bootstrap) {
    if (GPSDRSameOrigin(url, configured)) return YES;
    if (url.isFileURL && bootstrap.isFileURL && !url.query.length && !url.fragment.length) return [url.URLByStandardizingPath isEqual:bootstrap.URLByStandardizingPath];
    return [url.absoluteString isEqualToString:@"about:blank"];
}
static BOOL GPSDRTrustedBridge(NSURL *frame, NSURL *configured, BOOL mainFrame) { return mainFrame && GPSDRSameOrigin(frame, configured); }
