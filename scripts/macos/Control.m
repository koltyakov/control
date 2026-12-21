#import <CoreServices/CoreServices.h>
#import <ServiceManagement/ServiceManagement.h>

int main(int argc, const char *argv[]) {
    @autoreleasepool {
        if (argc == 2 && strcmp(argv[1], "--register") == 0) {
            NSURL *url = NSBundle.mainBundle.bundleURL;
            OSStatus status = LSRegisterURL((__bridge CFURLRef)url, true);
            if (status != noErr) fprintf(stderr, "LSRegisterURL failed: %d\n", (int)status);
            return status == noErr ? 0 : 1;
        }
        if (@available(macOS 13, *)) [SMAppService openSystemSettingsLoginItems];
        return 0;
    }
}
