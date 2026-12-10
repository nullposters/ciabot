// swift-tools-version: 6.1
import PackageDescription

let package = Package(
    name: "CIABot",
    platforms: [.macOS(.v14)],
    products: [.executable(name: "ciabot", targets: ["CIABot"])],
    dependencies: [
        .package(url: "https://github.com/DiscordBM/DiscordBM", exact: "1.16.2"),
    ],
    targets: [
        .target(name: "CIABotCore"),
        .executableTarget(
            name: "CIABot",
            dependencies: ["CIABotCore", .product(name: "DiscordBM", package: "DiscordBM")]
        ),
        .testTarget(name: "CIABotCoreTests", dependencies: ["CIABotCore"]),
    ]
)
