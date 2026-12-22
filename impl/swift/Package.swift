// swift-tools-version: 6.1
import PackageDescription

let package = Package(
    name: "CIABot",
    platforms: [.macOS(.v14)],
    products: [
        .executable(name: "ciabot", targets: ["CIABot"]),
    ],
    dependencies: [
        .package(url: "https://github.com/DiscordBM/DiscordBM", exact: "1.16.2"),
        .package(url: "https://github.com/vapor/sqlite-nio.git", exact: "1.13.2"),
        .package(url: "https://github.com/vapor/postgres-nio.git", exact: "1.33.3"),
        .package(url: "https://github.com/apple/swift-nio.git", exact: "2.106.0"),
        .package(url: "https://github.com/apple/swift-crypto.git", exact: "5.2.0"),
        .package(url: "https://github.com/apple/swift-log.git", from: "1.5.3"),
        .package(url: "https://github.com/dduan/TOMLDecoder.git", exact: "0.4.5"),
    ],
    targets: [
        .target(name: "CIABotCore", dependencies: [
            .product(name: "Crypto", package: "swift-crypto"),
            .product(name: "SQLiteNIO", package: "sqlite-nio"),
            .product(name: "PostgresNIO", package: "postgres-nio"),
            .product(name: "NIOTLS", package: "swift-nio"),
            .product(name: "Logging", package: "swift-log"),
            .product(name: "TOMLDecoder", package: "TOMLDecoder"),
        ]),
        .executableTarget(
            name: "CIABot",
            dependencies: ["CIABotCore", .product(name: "DiscordBM", package: "DiscordBM"),
                           .product(name: "Logging", package: "swift-log")]
        ),
        .testTarget(
            name: "CIABotCoreTests",
            dependencies: ["CIABotCore", .product(name: "SQLiteNIO", package: "sqlite-nio"),
                           .product(name: "TOMLDecoder", package: "TOMLDecoder")]
        ),
        .testTarget(
            name: "CIABotAdapterTests",
            dependencies: ["CIABot", "CIABotCore", .product(name: "DiscordBM", package: "DiscordBM")]
        ),
    ]
)
