import NIOTLS
import PostgresNIO

/// NIOSSL can accept the peer IP even when given a DNS hostname. For verify-full
/// DNS endpoints, finish TLS and check the DNS SAN on the same socket before
/// handing it to PostgresNIO for startup and authentication.
final class PostgreSQLTLS: ChannelInboundHandler, RemovableChannelHandler {
    typealias InboundIn = ByteBuffer

    private let host: String
    private let tls: NIOSSLContext
    private let ready: EventLoopPromise<Void>
    private var negotiating = false

    private init(host: String, tls: NIOSSLContext, ready: EventLoopPromise<Void>) {
        self.host = host
        self.tls = tls
        self.ready = ready
    }

    static func connect(_ config: PostgresConnection.Configuration, logger: Logger) async throws -> PostgresConnection {
        guard let tls = config.tls.sslContext, tls.configuration.certificateVerification == .fullVerification,
              let host = config.host, let port = config.port, (try? SocketAddress(ipAddress: host, port: port)) == nil else {
            return try await PostgresConnection.connect(configuration: config, id: 0, logger: logger)
        }

        let loop = MultiThreadedEventLoopGroup.singleton.next()
        let deadline = NIODeadline.now() + config.options.connectTimeout
        let channel = try await ClientBootstrap(group: loop).connectTimeout(config.options.connectTimeout)
            .connect(host: host, port: port).get()
        do {
            try await withTaskCancellationHandler {
                try await loop.flatSubmit { () -> EventLoopFuture<Void> in
                    guard channel.isActive else { return loop.makeFailedFuture(PostgreSQLStoreError.connection) }
                    let ready = loop.makePromise(of: Void.self)
                    let timeout = loop.scheduleTask(deadline: deadline) {
                        ready.fail(PostgreSQLStoreError.connection)
                    }
                    ready.futureResult.whenComplete { _ in timeout.cancel() }
                    do {
                        let handler = PostgreSQLTLS(host: host, tls: tls, ready: ready)
                        try channel.pipeline.syncOperations.addHandler(handler)
                        // PostgreSQL SSLRequest, followed by precisely one response byte.
                        var request = channel.allocator.buffer(capacity: 8)
                        request.writeInteger(Int32(8))
                        request.writeInteger(Int32(80877103))
                        channel.writeAndFlush(request).cascadeFailure(to: ready)
                    } catch { ready.fail(error) }
                    return ready.futureResult
                }.get()
            } onCancel: {
                channel.close(promise: nil)
            }
            try Task.checkCancellation()
            var secured = PostgresConnection.Configuration(establishedChannel: channel, username: config.username,
                                                            password: config.password, database: config.database)
            secured.options = config.options
            secured.options.connectTimeout = deadline - .now()
            return try await PostgresConnection.connect(on: loop, configuration: secured, id: 0, logger: logger)
        } catch {
            channel.close(promise: nil)
            throw error
        }
    }

    func channelRead(context: ChannelHandlerContext, data: NIOAny) {
        let response = unwrapInboundIn(data)
        guard !negotiating, response.readableBytesView.elementsEqual("S".utf8) else {
            ready.fail(PostgreSQLStoreError.connection)
            return
        }
        negotiating = true
        do {
            let ssl = try NIOSSLClientHandler(context: tls, serverHostname: host)
            try context.pipeline.syncOperations.addHandler(ssl, position: .before(self))
        } catch { ready.fail(error) }
    }

    func userInboundEventTriggered(context: ChannelHandlerContext, event: Any) {
        guard case TLSUserEvent.handshakeCompleted = event else {
            context.fireUserInboundEventTriggered(event)
            return
        }
        let pipeline = context.pipeline.syncOperations
        guard let certificate = try? pipeline.nioSSL_peerCertificate(),
              Self.matchesDNS(host: host, certificate: certificate) else {
            ready.fail(PostgreSQLStoreError.connection)
            return
        }
        pipeline.removeHandler(self, promise: ready)
    }

    func channelInactive(context: ChannelHandlerContext) {
        ready.fail(PostgreSQLStoreError.connection)
        context.fireChannelInactive()
    }

    func errorCaught(context: ChannelHandlerContext, error: any Error) {
        ready.fail(error)
    }

    static func matchesDNS(host: String, certificate: NIOSSLCertificate) -> Bool {
        guard let name = normalizedDNSName(host) else { return false }
        let suffix = name.drop(while: { $0 != "." })
        return certificate._subjectAlternativeNames().contains { san in
            guard san.nameType == .dnsName,
                  let pattern = normalizedDNSName(String(decoding: san.contents, as: UTF8.self)) else { return false }
            // Only a complete, single leftmost label can be a wildcard.
            return pattern == name || (!suffix.isEmpty && pattern == "*" + suffix)
        }
    }

    private static func normalizedDNSName(_ name: String) -> String? {
        guard name.utf8.allSatisfy({ $0 < 128 }) else { return nil }
        let labels = name.hasSuffix(".") ? name.dropLast() : name[...]
        guard !labels.isEmpty, !labels.split(separator: ".", omittingEmptySubsequences: false).contains("") else { return nil }
        return labels.lowercased()
    }
}
