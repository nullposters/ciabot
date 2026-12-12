import CIABotCore
import Foundation
#if canImport(FoundationNetworking)
import FoundationNetworking
#endif

/// Resolve Facebook's share links before asking yt-dlp's site extractor for the video.
struct FacebookResolver: Sendable {
    typealias Redirect = @Sendable (URL, TimeInterval) async throws -> String
    private let redirect: Redirect

    init(redirect: @escaping Redirect = location) { self.redirect = redirect }

    func resolve(_ address: String, until deadline: ContinuousClock.Instant) async throws -> String {
        guard let initial = URLComponents(string: address), let host = initial.host?.lowercased(),
              FacebookLink.isHost(host), FacebookLink.isShortHost(host)
                || initial.percentEncodedPath.hasPrefix("/share/")
                || initial.percentEncodedPath.hasPrefix("/reel/")
                || initial.percentEncodedPath.hasPrefix("/reels/")
        else { return address }

        var parts = initial
        var visited = Set<URL>()
        while true {
            try Task.checkCancellation()
            let remaining = ContinuousClock.now.duration(to: deadline)
            guard remaining > .zero else { throw LocalVideoFetcher.Failure.timeout }
            guard parts.scheme?.lowercased() == "https", parts.user == nil, parts.password == nil,
                  parts.port == nil, let host = parts.percentEncodedHost?.lowercased(), FacebookLink.isHost(host)
            else { throw LocalVideoFetcher.Failure.noVideo }

            var path = parts.percentEncodedPath
            let query = TrackingQuery.cleaned(parts.percentEncodedQuery.map { "?" + $0 } ?? "", host: host)
            guard FacebookLink.matches(host: host, path: path, query: query) else { throw LocalVideoFetcher.Failure.noVideo }
            if path.hasPrefix("/reels/") {
                path = "/reel/" + path.dropFirst("/reels/".count)
            }
            // The extractor would treat a numeric prefix of an opaque token as a different Reel.
            if path.hasPrefix("/reel/"), path.wholeMatch(of: #/\/reel\/[0-9]+\/?/#) == nil {
                throw LocalVideoFetcher.Failure.noVideo
            }
            guard let url = URL(string: "https://" + host + path + query) else { throw LocalVideoFetcher.Failure.noVideo }
            guard FacebookLink.isShortHost(host) || path.hasPrefix("/share/") else { return url.absoluteString }

            guard visited.count < 3, visited.insert(url).inserted else { throw LocalVideoFetcher.Failure.noVideo }
            let location = try await redirect(url, min(4, remaining / .seconds(1)))
            guard !location.isEmpty, let next = URL(string: location, relativeTo: url),
                  let nextParts = URLComponents(url: next, resolvingAgainstBaseURL: true)
            else { throw LocalVideoFetcher.Failure.noVideo }
            parts = nextParts
        }
    }

    private static func location(for url: URL, timeout: TimeInterval) async throws -> String {
        let config = URLSessionConfiguration.ephemeral
        config.timeoutIntervalForResource = timeout
        config.httpShouldSetCookies = false
        config.httpCookieStorage = nil
        config.urlCredentialStorage = nil
        config.urlCache = nil
        // Install on both the session and task so FoundationNetworking and Darwin
        // both return each Location for validation before making another request.
        let redirects = StopRedirects()
        let session = URLSession(configuration: config, delegate: redirects, delegateQueue: nil)
        defer { session.invalidateAndCancel() }
        var request = URLRequest(url: url, timeoutInterval: timeout)
        request.httpMethod = "HEAD"
        let (_, response) = try await session.data(for: request, delegate: redirects)
        guard let http = response as? HTTPURLResponse, [301, 302, 303, 307, 308].contains(http.statusCode),
              let location = http.value(forHTTPHeaderField: "Location") else { throw LocalVideoFetcher.Failure.noVideo }
        return location
    }

    private final class StopRedirects: NSObject, URLSessionTaskDelegate {
        func urlSession(_ session: URLSession, task: URLSessionTask, willPerformHTTPRedirection response: HTTPURLResponse,
                        newRequest request: URLRequest, completionHandler: @escaping @Sendable (URLRequest?) -> Void) {
            completionHandler(nil)
        }
    }
}
