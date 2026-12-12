import Foundation
#if canImport(Darwin)
import Darwin
#else
import Glibc
#endif

/// The bot loads local assets only. An explicit path always wins, even if it is unusable.
enum TopicAssets: Equatable {
    case off, missingExecutable, missingModel
    case installed(executable: String, model: String)

    static let modelName = "all-MiniLM-L6-v2-ggml-model-f16.gguf"

    init(environment: [String: String]) {
        func value(_ key: String) -> String? {
            guard let text = environment[key]?.trimmingCharacters(in: .whitespacesAndNewlines),
                  !text.isEmpty else { return nil }
            return text
        }
        let model = value("CIABOT_TOPIC_MODEL")
        if model?.lowercased() == "off" {
            self = .off
            return
        }

        let dataHome = [value("XDG_DATA_HOME"), value("HOME").map { $0 + "/.local/share" }]
            .compactMap { $0 }.first { $0.hasPrefix("/") }
        let directory = dataHome.map { $0 + "/ciabot" }
        let files = FileManager.default
        func regularFile(_ path: String) -> Bool {
            guard path.hasPrefix("/") else { return false }
            let file = URL(fileURLWithPath: path).resolvingSymlinksInPath()
            return (try? file.resourceValues(forKeys: [.isRegularFileKey]).isRegularFile) == true
        }
        var candidates: [String] = []
        if let executable = value("CIABOT_TOPIC_EXECUTABLE") {
            candidates.append(executable)
        } else {
            // Never search the working directory through empty or relative PATH entries.
            if let directory { candidates.append(directory + "/bin/llama-embedding") }
            for path in environment["PATH", default: ""].split(separator: ":") where path.hasPrefix("/") {
                candidates.append(path + "/llama-embedding")
            }
        }
        guard let executable = candidates.first(where: { regularFile($0) && files.isExecutableFile(atPath: $0) }) else {
            self = .missingExecutable
            return
        }
        guard let model = model ?? directory.map({ $0 + "/models/" + Self.modelName }),
              regularFile(model), files.isReadableFile(atPath: model) else {
            self = .missingModel
            return
        }
        self = .installed(executable: executable, model: model)
    }
}

extension TopicScoring {
    package static func local(environment: [String: String], diagnostic: @escaping @Sendable (String) -> Void = { _ in }) -> Self {
        switch TopicAssets(environment: environment) {
        case .off:
            return .off
        case .missingExecutable:
            diagnostic("Topic model unavailable. Install llama-embedding or set CIABOT_TOPIC_EXECUTABLE.")
        case .missingModel:
            diagnostic("Topic model unavailable. Install the MiniLM GGUF or set CIABOT_TOPIC_MODEL.")
        case let .installed(executable, model):
            let runtime = LocalTopicModel(executable: executable, model: model)
            runtime.probe(diagnostic: diagnostic)
            return Self(state: { runtime.state }, embed: { runtime.embed($0) })
        }
        return Self(state: { .unavailable("not available") }, embed: { _ in nil })
    }
}

private final class LocalTopicModel: @unchecked Sendable {
    let executable: String
    let model: String
    private let stateLock = NSLock()
    private var availability: TopicScoring.State = .unavailable("loading")
    private let inferenceLock = NSLock()
    var state: TopicScoring.State { stateLock.withLock { availability } }

    init(executable: String, model: String) {
        self.executable = executable
        self.model = model
    }

    func probe(diagnostic: @escaping @Sendable (String) -> Void) {
        DispatchQueue.global(qos: .utility).async {
            let ready = self.embed(["topic model readiness"]) != nil
            self.stateLock.withLock { self.availability = ready ? .ready : .unavailable("not available") }
            if !ready { diagnostic("Topic model probe failed. Check the llama-embedding build and GGUF file.") }
        }
    }

    func embed(_ texts: [String]) -> [[Double]]? {
        inferenceLock.withLock {
            var vectors: [[Double]] = []
            for start in stride(from: 0, to: texts.count, by: 32) {
                let batch = Array(texts[start..<min(start + 32, texts.count)])
                var output = run(batch)
                // llama-embedding checks each sequence's token length *before* inference.
                // On context overflow only, truncate long inputs to a prefix within the BERT window.
                if output?.contextExceeded == true {
                    let shortened = batch.map { String($0.unicodeScalars.prefix(254)) }
                    guard shortened != batch else { return nil }
                    output = run(shortened)
                }
                guard let output, output.status == 0,
                      let result = try? JSONDecoder().decode([[Double]].self, from: output.stdout),
                      result.count == batch.count,
                      result.allSatisfy({ !$0.isEmpty && $0.allSatisfy(\.isFinite) && $0.contains(where: { $0 != 0 }) })
                else { return nil }
                vectors += result
            }
            return vectors
        }
    }

    private func run(_ texts: [String]) -> EmbeddingProcess.Output? {
        var separator = UUID().uuidString
        while texts.contains(where: { $0.contains(separator) }) { separator = UUID().uuidString }
        let args = [
            "--file", "/dev/stdin", "--model", model, "--pooling", "mean", "--embd-normalize", "2",
            "--embd-output-format", "array", "--embd-separator", separator, "--no-escape", "--log-verbosity", "1",
            "--n-gpu-layers", "0", "--threads", "2", "--ctx-size", "512", "--batch-size", "512",
        ]
        return EmbeddingProcess.run(executable: executable, arguments: args, input: Data(texts.joined(separator: separator).utf8),
                                    outputLimit: 16_384 * texts.count + 4096, timeout: 30)
    }
}

/// Run the operator-provisioned CPU encoder with private stdin. Keep both output streams bounded,
/// and enforce the deadline even if the child is silent or ignores graceful termination.
enum EmbeddingProcess {
    struct Output {
        let status: Int32
        let stdout: Data
        let contextExceeded: Bool
    }

    static func run(executable: String, arguments: [String], input: Data, outputLimit: Int, timeout: TimeInterval) -> Output? {
        let source = Pipe(), destination = Pipe(), errors = Pipe()
        let task = Process()
        task.executableURL = URL(fileURLWithPath: executable)
        task.arguments = arguments
        task.environment = [:]
        task.standardInput = source
        task.standardOutput = destination
        task.standardError = errors

        // Retain a reader through writeInput. A child that exits before reading can never
        // deliver SIGPIPE to the bot. Nonblocking writes also handle inputs bigger than a pipe.
        let fd = dup(source.fileHandleForReading.fileDescriptor)
        guard fd >= 0 else { return nil }
        defer { _ = close(fd) }
        let writer = source.fileHandleForWriting.fileDescriptor
        let flags = fcntl(writer, F_GETFL)
        guard flags >= 0, fcntl(writer, F_SETFL, flags | O_NONBLOCK) == 0 else { return nil }
        do { try task.run() } catch { return nil }
        let stop: @Sendable () -> Void = { if task.isRunning { _ = kill(task.processIdentifier, SIGKILL) } }
        let deadline = DispatchWorkItem(block: stop)
        DispatchQueue.global().asyncAfter(deadline: .now() + timeout, execute: deadline)
        defer { deadline.cancel() }

        let stdout = Collector(destination.fileHandleForReading, limit: outputLimit, stop: stop)
        let stderr = Collector(errors.fileHandleForReading, limit: 16_384, stop: stop)
        let sent = writeInput(input, to: writer, whileRunning: task)
        try? source.fileHandleForWriting.close()
        if !sent { stop() }
        task.waitUntilExit()
        guard let bytes = stdout.result(), let diagnostic = stderr.result(), sent,
              task.terminationReason == .exit else { return nil }
        let tooLong = task.terminationStatus == 1 && diagnostic.range(of: Data("exceeds batch size".utf8)) != nil
        return Output(status: task.terminationStatus, stdout: bytes, contextExceeded: tooLong)
    }

    private static func writeInput(_ data: Data, to fd: Int32, whileRunning task: Process) -> Bool {
        data.withUnsafeBytes { bytes in
            guard let base = bytes.baseAddress else { return true }
            var written = 0
            while written < bytes.count, task.isRunning {
                let count = write(fd, base.advanced(by: written), bytes.count - written)
                if count > 0 { written += count; continue }
                if count < 0 && errno == EINTR { continue }
                guard count < 0 && (errno == EAGAIN || errno == EWOULDBLOCK) else { return false }
                var wait = pollfd(fd: fd, events: Int16(POLLOUT), revents: 0)
                if poll(&wait, 1, 50) < 0, errno != EINTR { return false }
            }
            return written == bytes.count
        }
    }

    /// Only the collector queue writes data. The caller reads it after the group completes.
    private final class Collector: @unchecked Sendable {
        private let finished = DispatchGroup()
        private var data: Data?

        init(_ file: FileHandle, limit: Int, stop: @escaping @Sendable () -> Void) {
            DispatchQueue.global().async(group: finished) {
                do {
                    var buffer = Data()
                    while let chunk = try file.read(upToCount: 8192), !chunk.isEmpty {
                        guard chunk.count <= limit - buffer.count else { stop(); return }
                        buffer.append(chunk)
                    }
                    self.data = buffer
                } catch { stop() }
            }
        }

        func result() -> Data? {
            finished.wait()
            return data
        }
    }
}
