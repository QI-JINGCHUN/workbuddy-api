// protocol_darwin.m macOS 侧的协议接管与深链接收实现（Objective-C）。
//
// 与 Windows 的机制对照：
//
//	Windows                                  macOS
//	---------------------------------------  ------------------------------------------
//	HKCU\Software\Classes\office-raccoon     LaunchServices 的 scheme → bundle 绑定
//	键下 shell\open\command 指向 exe         LSSetDefaultHandlerForURLScheme(scheme, id)
//	系统以命令行 "exe --raccoon-callback …"  Apple Event（kInternetEventClass/kAEGetURL）
//	唤起新进程，参数里带深链                 投递给**已在运行**的 app，无命令行参数
//
// 因此 macOS 上不能靠 os.Args 拿深链，必须注册 NSAppleEventManager 的
// kAEGetURL handler。这也意味着「无托盘模式」在 macOS 上收不到回调：
// 那时代码里根本没有 NSApplication 与 run loop（见 InstallURLEventHandler 的注释）。
//
// 本文件只做三件事，全部是薄封装，业务判断留在 Go 侧：
//   1. 安装 URL 事件处理器，收到深链后回调 Go 的 wbHandleURL
//   2. 读写某个 scheme 的默认处理器 bundle id（= 接管 / 恢复）
//   3. 让 LaunchServices 重新扫描一个 .app（= lsregister -f，注册前置条件）
//
// 内存管理：本文件按非 ARC 编译（cgo 默认不开 -fobjc-arc），故每次
// CF 创建都显式 CFRelease；handler 对象是进程级单例，故意不释放。

#import <Foundation/Foundation.h>
#import <AppKit/AppKit.h>
#import <CoreServices/CoreServices.h>

// LSSetDefaultHandlerForURLScheme / LSCopyDefaultHandlerForURLScheme 自
// macOS 10.15 起被标记 deprecated（建议改用 -[NSWorkspace URLForApplicationToOpenURL:]），
// 但 NSWorkspace 只能**查询**「哪个 app 能打开」，没有设置默认处理器的能力 ——
// 要做「登录期间接管 office-raccoon:// 」就必须用这对 API。二者至今仍可用，
// 故此处显式抑制弃用告警，避免每次构建都刷一屏噪音。
#pragma clang diagnostic ignored "-Wdeprecated-declarations"

// Go 侧导出（见 protocol_darwin.go 的 //export wbHandleURL）。
// 约定：只在本次调用期间有效，Go 侧必须先拷贝再返回。
extern void wbHandleURL(char *url);

#pragma mark - Apple Event：接收深链

@interface WBURLHandler : NSObject
- (void)handleGetURLEvent:(NSAppleEventDescriptor *)event
           withReplyEvent:(NSAppleEventDescriptor *)replyEvent;
@end

@implementation WBURLHandler

- (void)handleGetURLEvent:(NSAppleEventDescriptor *)event
           withReplyEvent:(NSAppleEventDescriptor *)replyEvent {
  NSAppleEventDescriptor *desc = [event paramDescriptorForKeyword:keyDirectObject];
  NSString *url = [desc stringValue];
  if (url.length == 0) {
    return;
  }
  // UTF8String 指向 NSString 内部缓冲区，生命周期由 autorelease pool 保证；
  // Go 侧用 C.GoString 立即拷贝。
  wbHandleURL((char *)[url UTF8String]);
}

@end

static WBURLHandler *gURLHandler = nil;

// wb_install_url_handler 幂等安装 kAEGetURL 处理器。
//
// 必须在主线程、且 NSApplication 已初始化之后调用（实现里走
// systray.Run 的 onReady 回调，那时两者都成立）。重复调用直接返回。
void wb_install_url_handler(void) {
  if (gURLHandler != nil) {
    return;
  }
  gURLHandler = [[WBURLHandler alloc] init];
  [[NSAppleEventManager sharedAppleEventManager]
      setEventHandler:gURLHandler
          andSelector:@selector(handleGetURLEvent:withReplyEvent:)
        forEventClass:kInternetEventClass
           andEventID:kAEGetURL];
}

#pragma mark - LaunchServices：scheme 默认处理器

// wb_set_default_handler 把 scheme 的默认处理器设为 bundleID。
// 返回 0 表示成功，非 0 为 CoreServices 的 OSStatus 错误码。
//
// 前提：目标 app 必须已注册到 LaunchServices（见 wb_register_bundle），
// 否则返回 kLSApplicationNotFoundErr(-10814)。
int wb_set_default_handler(const char *scheme, const char *bundleID) {
  CFStringRef s = CFStringCreateWithCString(kCFAllocatorDefault, scheme, kCFStringEncodingUTF8);
  CFStringRef b = CFStringCreateWithCString(kCFAllocatorDefault, bundleID, kCFStringEncodingUTF8);
  if (s == NULL || b == NULL) {
    if (s) CFRelease(s);
    if (b) CFRelease(b);
    return -1;
  }
  OSStatus st = LSSetDefaultHandlerForURLScheme(s, b);
  CFRelease(s);
  CFRelease(b);
  return (int)st;
}

// wb_copy_default_handler 返回 scheme 当前默认处理器的 bundle id。
// 无默认处理器时返回 NULL。调用方负责 free()。
char *wb_copy_default_handler(const char *scheme) {
  CFStringRef s = CFStringCreateWithCString(kCFAllocatorDefault, scheme, kCFStringEncodingUTF8);
  if (s == NULL) {
    return NULL;
  }
  CFStringRef h = LSCopyDefaultHandlerForURLScheme(s);
  CFRelease(s);
  if (h == NULL) {
    return NULL;
  }
  CFIndex maxLen = CFStringGetMaximumSizeForEncoding(CFStringGetLength(h), kCFStringEncodingUTF8) + 1;
  char *out = (char *)malloc((size_t)maxLen);
  if (out != NULL && !CFStringGetCString(h, out, maxLen, kCFStringEncodingUTF8)) {
    free(out);
    out = NULL;
  }
  CFRelease(h);
  return out;
}

// wb_register_bundle 让 LaunchServices 重新扫描指定 .app（等价 lsregister -f）。
// 返回 0 表示成功，非 0 为 OSStatus 错误码。
int wb_register_bundle(const char *appPath) {
  CFURLRef url = CFURLCreateFromFileSystemRepresentation(
      kCFAllocatorDefault, (const UInt8 *)appPath, (CFIndex)strlen(appPath), true);
  if (url == NULL) {
    return -1;
  }
  OSStatus st = LSRegisterURL(url, true);
  CFRelease(url);
  return (int)st;
}
