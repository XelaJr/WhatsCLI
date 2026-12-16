#import <AppKit/AppKit.h>
#import <ImageIO/ImageIO.h>

// Access only explicitly advertised image data. In particular, do not use
// NSImage's URL and filename pasteboard conversions.
int wcReadImage(void **out, int limit, int maxPixels) {
    @autoreleasepool {
        NSPasteboard *board = [NSPasteboard generalPasteboard];
        NSString *type = [board availableTypeFromArray:@[NSPasteboardTypePNG, @"public.jpeg", NSPasteboardTypeTIFF]];
        if (!type) return 0;
        NSData *data = [board dataForType:type];
        if (!data.length) return -2;
        if (data.length > limit) return -1;

        // Some macOS applications provide TIFF only. Inspect dimensions
        // before rasterizing just the first frame, even for a multipage TIFF.
        if ([type isEqualToString:NSPasteboardTypeTIFF]) {
            CGImageSourceRef source = CGImageSourceCreateWithData((CFDataRef)data, NULL);
            if (!source) return 0;
            NSDictionary *props = [(NSDictionary *)CGImageSourceCopyPropertiesAtIndex(source, 0, NULL) autorelease];
            NSUInteger w = [props[(NSString *)kCGImagePropertyPixelWidth] unsignedIntegerValue];
            NSUInteger h = [props[(NSString *)kCGImagePropertyPixelHeight] unsignedIntegerValue];
            if (!w || !h || w > 8192 || h > 8192 || w * h > maxPixels) {
                CFRelease(source);
                return -1;
            }
            CGImageRef image = CGImageSourceCreateImageAtIndex(source, 0, NULL);
            CFRelease(source);
            if (!image) return 0;
            NSBitmapImageRep *rep = [[[NSBitmapImageRep alloc] initWithCGImage:image] autorelease];
            CGImageRelease(image);
            data = [rep representationUsingType:NSBitmapImageFileTypePNG properties:@{}];
            if (!data.length) return 0;
            if (data.length > limit) return -1;
        }
        *out = malloc(data.length);
        if (!*out) return -2;
        [data getBytes:*out length:data.length];
        return (int)data.length;
    }
}

int wcWriteImage(const void *png, size_t length) {
    @autoreleasepool {
        NSData *data = [NSData dataWithBytes:png length:length];
        NSPasteboard *board = [NSPasteboard generalPasteboard];
        [board clearContents];
        return [board setData:data forType:NSPasteboardTypePNG];
    }
}
