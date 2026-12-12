import CIABotCore
import Foundation
#if canImport(Glibc)
import Glibc
#else
import Darwin
#endif

/// Use a native HTTPS download to stdout. No cache, archive, merger or temporary media files.
struct LocalVideoFetcher: VideoFetcher {
    enum Failure: Error { case unavailable, timeout, tooLarge, failed, noVideo }
    typealias Run = @Sendable ([String], Int, ContinuousClock.Instant) async throws -> Data
    private let run: Run?
    private let resolver: FacebookResolver

    init(executable: String? = ProcessInfo.processInfo.environment["CIABOT_YTDLP"],
         resolver: FacebookResolver = .init()) {
        self.resolver = resolver
        let search = ProcessInfo.processInfo.environment["PATH", default: ""].split(separator: ":")
        let candidates = executable.map { [$0] } ?? search.map { $0 + "/yt-dlp" }
        guard let binary = candidates.first(where: { path in
            guard path.hasPrefix("/"), FileManager.default.isExecutableFile(atPath: path) else { return false }
            let file = URL(fileURLWithPath: path).resolvingSymlinksInPath()
            return (try? file.resourceValues(forKeys: [.isRegularFileKey]).isRegularFile) == true
        }) else {
            self.run = nil
            return
        }
        self.run = { arguments, limit, deadline in
            try await Self.output(binary, arguments: arguments, limit: limit, deadline: deadline)
        }
    }

    init(resolver: FacebookResolver = .init(), run: @escaping Run) {
        self.resolver = resolver
        self.run = run
    }

    private struct Info: Decodable {
        struct Format: Decodable {
            let format_id: String
            let ext: String?
            let vcodec: String?
            let acodec: String?
            let transport: String?
            enum CodingKeys: String, CodingKey { case format_id, ext, vcodec, acodec, transport = "protocol" }
        }
        let formats: [Format]?
        let entries: [Info?]?
        let playlist_index: Int?
    }

    func fetch(_ address: String, limit: Int) async throws -> Video {
        guard let run else { throw Failure.unavailable }
        let deadline = ContinuousClock.now.advanced(by: .seconds(30))
        let url = try await resolver.resolve(address, until: deadline)
        let common = ["--ignore-config", "--no-cache-dir", "--no-warnings", "--no-progress",
                      "--socket-timeout", "10", "--retries", "0", "--use-extractors", "default,-generic"]
        let metadata = try await run(common + ["-J", "--playlist-end", "20", "--", url], 16 << 20, deadline)
        let post = try JSONDecoder().decode(Info.self, from: metadata)
        for (offset, entry) in (post.entries ?? [post]).enumerated() {
            guard let entry else { continue }
            let videos = (entry.formats ?? []).filter {
                $0.vcodec != "none"
                    && !["jpg", "jpeg", "png", "webp", "avif"].contains($0.ext ?? "")
            }
            guard !videos.isEmpty else { continue }
            // Commit to the carousel's first video before checking transport or muxing.
            guard let format = videos.last(where: {
                $0.transport == "https" && $0.ext == "mp4" && !$0.format_id.hasPrefix("dash-")
                    && ($0.vcodec == nil || $0.acodec != "none")
            }), format.format_id.wholeMatch(of: #/[A-Za-z0-9._-]+/#) != nil else { throw Failure.noVideo }
            let args = common + ["--playlist-items", String(entry.playlist_index ?? (offset + 1)),
                                 "--max-filesize", String(limit), "--fixup", "never", "--downloader", "native",
                                 "-f", format.format_id, "-o", "-", "--", url]
            let bytes = try await run(args, limit, deadline)
            guard bytes.count <= limit else { throw Failure.tooLarge }
            guard bytes.count >= 12, bytes[4..<8].elementsEqual("ftyp".utf8) else { throw Failure.noVideo }
            return Video(bytes: bytes)
        }
        throw Failure.noVideo
    }

    /// Poll nonblocking stdout to keep cancellation and the deadline effective even on a silent child.
    static func output(_ path: String, arguments: [String], limit: Int, deadline: ContinuousClock.Instant,
                       stopGrace: Duration = .seconds(5)) async throws -> Data {
        try Task.checkCancellation()
        let child = Process()
        child.executableURL = URL(fileURLWithPath: path)
        child.arguments = arguments
        child.standardInput = FileHandle.nullDevice
        child.standardError = FileHandle.nullDevice
        child.environment = ["PATH": ProcessInfo.processInfo.environment["PATH", default: "/usr/bin:/bin"]]
        let pipe = Pipe()
        child.standardOutput = pipe
        let handle = pipe.fileHandleForReading
        defer { try? handle.close() }
        let fd = handle.fileDescriptor
        guard fcntl(fd, F_SETFL, O_NONBLOCK) != -1 else { throw Failure.failed }
        try launch(child)
        defer { child.waitUntilExit() }
        do {
            return try await readOutput(child, fd: fd, limit: limit, deadline: deadline)
        } catch {
            // The standalone yt-dlp launcher needs SIGTERM to remove its temporary runtime.
            // An independent task gives it the same grace period even on caller cancellation.
            if child.isRunning {
                let pid = child.processIdentifier
                let target = getpgid(pid) == pid ? -pid : pid
                _ = kill(target, SIGTERM)
                await Task {
                    let end = ContinuousClock.now + stopGrace
                    while child.isRunning || (target < 0 && kill(target, 0) == 0) {
                        if ContinuousClock.now >= end {
                            _ = kill(target, SIGKILL)
                            break
                        }
                        try? await Task.sleep(for: .milliseconds(10))
                    }
                }.value
            }
            throw error
        }
    }

    private static func launch(_ child: Process) throws {
        #if canImport(Glibc)
        // Linux Process inherits the Swift worker's blocked SIGTERM. Keep this
        // synchronous so the same thread restores its mask immediately after spawn.
        var term = sigset_t()
        var previous = sigset_t()
        sigemptyset(&term)
        sigaddset(&term, SIGTERM)
        guard pthread_sigmask(SIG_UNBLOCK, &term, &previous) == 0 else { throw Failure.failed }
        defer { pthread_sigmask(SIG_SETMASK, &previous, nil) }
        #endif
        try child.run()
    }

    private static func readOutput(_ child: Process, fd: Int32, limit: Int, deadline: ContinuousClock.Instant) async throws -> Data {
        var result = Data()
        var buffer = [UInt8](repeating: 0, count: 64 * 1024)
        while true {
            try Task.checkCancellation()
            guard ContinuousClock.now < deadline else { throw Failure.timeout }
            let n = read(fd, &buffer, buffer.count)
            if n > 0 {
                guard result.count + n <= limit else { throw Failure.tooLarge }
                result.append(contentsOf: buffer.prefix(n))
            } else if n == 0 && !child.isRunning {
                guard child.terminationStatus == 0 else { throw Failure.failed }
                return result
            } else if n < 0 && errno != EAGAIN && errno != EINTR {
                throw Failure.failed
            } else {
                try await Task.sleep(for: .milliseconds(5))
            }
        }
    }
}
