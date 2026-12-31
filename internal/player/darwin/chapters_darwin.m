#import "chapters_darwin.h"
#import <AVFoundation/AVFoundation.h>
#import <CoreMedia/CoreMedia.h>
#import <Foundation/Foundation.h>
#include <string.h>

int ga_read_chapters(const char *path, ga_chapter *out_chapters, int max_chapters) {
    if (!path || !out_chapters || max_chapters <= 0) return 0;
    @autoreleasepool {
        NSString *nsPath = [NSString stringWithUTF8String:path];
        if (!nsPath) return 0;
        NSURL *url = [NSURL fileURLWithPath:nsPath];
        AVURLAsset *asset = [AVURLAsset URLAssetWithURL:url options:nil];
        if (!asset) return 0;

        NSArray<NSLocale *> *locales = [asset availableChapterLocales];
        if (locales.count == 0) return 0;

        NSArray<AVTimedMetadataGroup *> *groups =
            [asset chapterMetadataGroupsBestMatchingPreferredLanguages:[NSLocale preferredLanguages]];
        if (groups.count == 0) {
            groups = [asset chapterMetadataGroupsWithTitleLocale:locales.firstObject containingItemsWithCommonKeys:@[AVMetadataCommonKeyTitle]];
        }

        int count = 0;
        for (AVTimedMetadataGroup *group in groups) {
            if (count >= max_chapters) break;
            double start = CMTimeGetSeconds(group.timeRange.start);
            double dur = CMTimeGetSeconds(group.timeRange.duration);
            if (isnan(start)) start = 0;
            if (isnan(dur) || dur < 0) dur = 0;

            NSString *title = @"";
            for (AVMetadataItem *item in group.items) {
                if ([item.commonKey isEqualToString:AVMetadataCommonKeyTitle] && item.stringValue) {
                    title = item.stringValue;
                    break;
                }
            }
            if (title.length == 0 && group.items.count > 0 && group.items.firstObject.stringValue) {
                title = group.items.firstObject.stringValue;
            }

            memset(&out_chapters[count], 0, sizeof(ga_chapter));
            strncpy(out_chapters[count].title, [title UTF8String] ?: "", sizeof(out_chapters[count].title) - 1);
            out_chapters[count].start_sec = start;
            out_chapters[count].end_sec = start + dur;
            count++;
        }
        return count;
    }
}

int ga_export_clip_m4a(const char *in_path, const char *out_path, double start_sec, double end_sec) {
    if (!in_path || !out_path || end_sec <= start_sec) return -1;
    @autoreleasepool {
        NSString *inStr = [NSString stringWithUTF8String:in_path];
        NSString *outStr = [NSString stringWithUTF8String:out_path];
        if (!inStr || !outStr) return -1;
        NSURL *inURL = [NSURL fileURLWithPath:inStr];
        NSURL *outURL = [NSURL fileURLWithPath:outStr];

        [[NSFileManager defaultManager] removeItemAtURL:outURL error:nil];

        AVURLAsset *asset = [AVURLAsset URLAssetWithURL:inURL options:nil];
        AVAssetExportSession *session =
            [[AVAssetExportSession alloc] initWithAsset:asset presetName:AVAssetExportPresetAppleM4A];
        if (!session) return -2;

        session.outputURL = outURL;
        session.outputFileType = AVFileTypeAppleM4A;
        CMTime start = CMTimeMakeWithSeconds(start_sec, 600);
        CMTime dur = CMTimeMakeWithSeconds(end_sec - start_sec, 600);
        session.timeRange = CMTimeRangeMake(start, dur);

        __block int rc = -3;
        dispatch_semaphore_t sem = dispatch_semaphore_create(0);
        [session exportAsynchronouslyWithCompletionHandler:^{
            if (session.status == AVAssetExportSessionStatusCompleted) {
                rc = 0;
            }
            dispatch_semaphore_signal(sem);
        }];
        dispatch_semaphore_wait(sem, DISPATCH_TIME_FOREVER);
        return rc;
    }
}
