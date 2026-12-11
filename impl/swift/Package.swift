// swift-tools-version: 6.1
import PackageDescription

let package = Package(
    name: "CIABot",
    platforms: [.macOS(.v14)],
    products: [.executable(name: "ciabot", targets: ["CIABot"])],
    dependencies: [
        .package(url: "https://github.com/DiscordBM/DiscordBM", exact: "1.16.2"),
        .package(url: "https://github.com/vapor/sqlite-nio.git", exact: "1.13.2"),
    ],
    targets: [
        .target(name: "CIABotCore", dependencies: [.product(name: "SQLiteNIO", package: "sqlite-nio")]),
        .executableTarget(
            name: "CIABot",
            dependencies: ["CIABotCore", .product(name: "DiscordBM", package: "DiscordBM")]
        ),
        .testTarget(
            name: "CIABotCoreTests",
            dependencies: ["CIABotCore", .product(name: "SQLiteNIO", package: "sqlite-nio")]
        ),
        .testTarget(
            name: "CIABotAdapterTests",
            dependencies: ["CIABot", "CIABotCore", .product(name: "DiscordBM", package: "DiscordBM")]
        ),
    ]
)
