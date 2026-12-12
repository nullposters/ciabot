import Foundation

extension TopicScoring {
    /// The optional llama.cpp embedding example takes tokenization and weights from one local GGUF.
    package static func local(executable: String?, model: String?) -> Self {
        guard executable != nil || model != nil else { return .off }
        guard let executable, executable.hasPrefix("/"), FileManager.default.isExecutableFile(atPath: executable),
              let model, model.hasPrefix("/"), FileManager.default.isReadableFile(atPath: model) else {
            return Self(state: { .unavailable("not available") }, embed: { _ in nil })
        }
        let runtime = LocalTopicModel(executable: executable, model: model)
        runtime.probe()
        return Self(state: { runtime.state }, embed: { runtime.embed($0) })
    }
}

/// Each bounded batch runs on CPU and receives its text on stdin. No message data enters
/// the command line, inherited environment, filesystem or diagnostic log.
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

    func probe() {
        DispatchQueue.global(qos: .utility).async {
            let ready = self.embed(["topic model readiness"]) != nil
            self.stateLock.withLock { self.availability = ready ? .ready : .unavailable("not available") }
        }
    }

    func embed(_ texts: [String]) -> [[Double]]? {
        inferenceLock.withLock {
            var vectors: [[Double]] = []
            // Bound each subprocess' memory and the number of simultaneously encoded sequences.
            for start in stride(from: 0, to: texts.count, by: 32) {
                let batch = texts[start..<min(start + 32, texts.count)]
                guard let result = run(batch), result.count == batch.count else { return nil }
                vectors += result
            }
            return vectors
        }
    }

    private func run(_ texts: ArraySlice<String>) -> [[Double]]? {
        // Plain text can itself contain any fixed delimiter, as can moderator-supplied examples.
        var separator = UUID().uuidString
        while texts.contains(where: { $0.contains(separator) }) { separator = UUID().uuidString }
        let input = Pipe(), output = Pipe()
        let task = Process()
        task.executableURL = URL(fileURLWithPath: executable)
        task.environment = [:]
        task.arguments = [
            "--file", "/dev/stdin", "--model", model, "--pooling", "mean", "--embd-normalize", "2",
            "--embd-output-format", "array", "--embd-separator", separator, "--no-escape",
            "--n-gpu-layers", "0", "--threads", "2", "--ctx-size", "512", "--batch-size", "512",
        ]
        task.standardInput = input
        task.standardOutput = output
        task.standardError = FileHandle.nullDevice
        do {
            try task.run()
            let timeout = DispatchWorkItem { if task.isRunning { task.terminate() } }
            DispatchQueue.global().asyncAfter(deadline: .now() + 30, execute: timeout)
            defer { timeout.cancel() }
            let data = Data(texts.joined(separator: separator).utf8)
            try input.fileHandleForWriting.write(contentsOf: data)
            try input.fileHandleForWriting.close()
            let response = try output.fileHandleForReading.readToEnd()
            task.waitUntilExit()
            guard task.terminationStatus == 0, let response else { return nil }
            let result = try JSONDecoder().decode([[Double]].self, from: response)
            guard result.allSatisfy({ !$0.isEmpty && $0.allSatisfy(\.isFinite) && $0.contains(where: { $0 != 0 }) }) else {
                return nil
            }
            return result
        } catch {
            try? input.fileHandleForWriting.close()
            if task.isRunning { task.terminate() }
            return nil
        }
    }
}
