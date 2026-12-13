// swift-tools-version: 6.0
// GuildKit: shared Apple Swift package for macOS, iOS/iPadOS, and tvOS.
// Spec: Dev Plan §2.7, §7.2, §7.3, WP-025; Master Plan 15.1–15.2, C27–C29, C33.

import PackageDescription

let package = Package(
    name: "GuildKit",
    defaultLocalization: "en",
    platforms: [
        .macOS(.v15),
        .iOS(.v18),
        .tvOS(.v18),
    ],
    products: [
        .library(name: "GuildKitCore", targets: ["GuildKitCore"]),
        .library(name: "GuildKitNet", targets: ["GuildKitNet"]),
        .library(name: "GuildKitState", targets: ["GuildKitState"]),
        .library(name: "GuildKitData", targets: ["GuildKitData"]),
        .library(name: "GuildKitDesign", targets: ["GuildKitDesign"]),
        .library(name: "GuildKitL10n", targets: ["GuildKitL10n"]),
    ],
    dependencies: [
        .package(url: "https://github.com/apple/swift-protobuf.git", from: "1.35.0"),
        .package(url: "https://github.com/connectrpc/connect-swift.git", from: "1.2.3"),
        .package(url: "https://github.com/groue/GRDB.swift.git", from: "7.0.0"),
    ],
    targets: [
        .target(
            name: "GuildKitCore",
            dependencies: [
                .product(name: "SwiftProtobuf", package: "swift-protobuf"),
                .product(name: "Connect", package: "connect-swift"),
            ],
            path: "Sources/GuildKitCore"
        ),
        .target(
            name: "GuildKitNet",
            dependencies: [
                "GuildKitCore",
                .product(name: "SwiftProtobuf", package: "swift-protobuf"),
                .product(name: "Connect", package: "connect-swift"),
            ],
            path: "Sources/GuildKitNet"
        ),
        .target(
            name: "GuildKitState",
            dependencies: [
                "GuildKitCore",
                "GuildKitNet",
                .product(name: "SwiftProtobuf", package: "swift-protobuf"),
            ],
            path: "Sources/GuildKitState"
        ),
        .target(
            name: "GuildKitData",
            dependencies: [
                "GuildKitCore",
                "GuildKitState",
                .product(name: "GRDB", package: "GRDB.swift"),
            ],
            path: "Sources/GuildKitData"
        ),
        .target(
            name: "GuildKitDesign",
            dependencies: [
                "GuildKitCore",
                "GuildKitState",
                "GuildKitL10n",
            ],
            path: "Sources/GuildKitDesign",
            resources: [
                .process("Gen/Icons.xcassets"),
            ]
        ),
        .target(
            name: "GuildKitL10n",
            dependencies: [
                "GuildKitCore",
            ],
            path: "Sources/GuildKitL10n",
            resources: [
                .copy("Gen/Localizable.xcstrings"),
            ]
        ),

        // Tests
        .testTarget(
            name: "GuildKitCoreTests",
            dependencies: ["GuildKitCore"]
        ),
        .testTarget(
            name: "GuildKitNetTests",
            dependencies: ["GuildKitCore", "GuildKitNet", "GuildKitState"]
        ),
        .testTarget(
            name: "GuildKitStateTests",
            dependencies: ["GuildKitCore", "GuildKitNet", "GuildKitState"]
        ),
        .testTarget(
            name: "GuildKitDataTests",
            dependencies: ["GuildKitCore", "GuildKitState", "GuildKitData"]
        ),
        .testTarget(
            name: "GuildKitDesignTests",
            dependencies: ["GuildKitDesign", "GuildKitL10n"]
        ),
        .testTarget(
            name: "GuildKitL10nTests",
            dependencies: ["GuildKitL10n"]
        ),
    ],
    swiftLanguageModes: [.v6]
)
