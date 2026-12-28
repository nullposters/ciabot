package bot

import (
	"context"
	"log/slog"
	"os"
	"runtime/debug"
	"strings"
	"time"

	"github.com/nullposters/ciabot/impl/go/internal/media"
)

// newVideoFetcher sets up video uploads (spec section 8.8), or returns nil to switch them off:
// when ytdlp is media.Off, or no yt-dlp is found. Links are fixed either way.
func newVideoFetcher(ctx context.Context, ytdlp string, log *slog.Logger) videoFetcher {
	if strings.EqualFold(ytdlp, media.Off) {
		log.Info("video uploads off (CIABOT_YTDLP=off)")
		return nil
	}
	tools, err := media.FindTools(ytdlp)
	if err != nil {
		log.Warn("video uploads off: embed fixes post links only", slog.Any("err", err))
		return nil
	}
	smaller := "on: a smaller rendition when there is one, else a re-encode to fit"
	if tools.FFmpeg == "" {
		smaller = "off (no ffmpeg/ffprobe): a video whose file is too big or isn't H.264 gets the link"
	}
	log.Info("video uploads on", slog.String("yt_dlp", tools.YtDlp), slog.String("smaller_versions", smaller))
	softMemoryLimit(log)
	fetcher := media.New(tools)
	if limit, err := fetcher.WatchMemory(); err != nil {
		log.Info("memory check off: a video's tools run until they're done or fail", slog.String("why", err.Error()))
	} else {
		log.Info("memory check on: a video's tools are stopped at 85% of the service's memory limit", slog.Int64("cgroup_max", limit))
	}
	go func() { // a yt-dlp that doesn't run shows up in the log at startup, not at the first link
		vctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		v, err := fetcher.Version(vctx)
		if err != nil {
			if ctx.Err() == nil {
				log.Warn("yt-dlp doesn't run; uploads will fall back to links", slog.Any("err", err))
			}
			return
		}
		log.Info("yt-dlp", slog.String("version", v))
	}()
	return fetcher
}

// softMemoryLimit makes the garbage collector keep the heap under 3/4 of the service's cgroup
// memory limit, so a video held in memory (and the request built around it) doesn't let the heap
// grow past it before a collection. Child processes and files in a tmpfs /tmp count against the
// cgroup too, hence the room left. It does nothing when GOMEMLIMIT is set or there's no limit to
// read (not Linux, or no limit set).
func softMemoryLimit(log *slog.Logger) {
	if os.Getenv("GOMEMLIMIT") != "" {
		return
	}
	self, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return
	}
	limit := cgroupMemoryMax(string(self), os.ReadFile)
	if limit <= 0 {
		return
	}
	debug.SetMemoryLimit(limit / 4 * 3)
	log.Info("soft memory limit set", slog.Int64("bytes", limit/4*3), slog.Int64("cgroup_max", limit))
}

// cgroupMemoryMax returns the lowest memory.max on the way from this process's cgroup (v2, as
// /proc/self/cgroup gives it) up to the root, or 0 if none is set.
func cgroupMemoryMax(procSelfCgroup string, read func(string) ([]byte, error)) int64 {
	_, limit := media.CgroupLimit(procSelfCgroup, read)
	return limit
}
