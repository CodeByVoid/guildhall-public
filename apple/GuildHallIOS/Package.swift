// swift-tools-version: 6.0
// GuildHallIOS: native iOS & iPadOS SwiftUI + UIKit client for Guild Hall.
// Spec: Dev Plan §9.1–§9.14, §14.1, WP-203..WP-207, WP-307; Master Plan Part 20 (C27, C29, C35, R1–R56).

import PackageDescription

let package = Package(
    name: "GuildHallIOS",
    defaultLocalization: "en",
    platforms: [
        .macOS(.v15),
        .iOS(.v18),
    ],
    products: [
        .library(name: "GuildHallIOSCore", targets: ["GuildHallIOSCore"]),
        .library(name: "GuildHallIOSApp", targets: ["GuildHallIOSApp"]),
    ],
    dependencies: [
        .package(path: "../GuildKit"),
    ],
    targets: [
        .target(
            name: "GuildHallIOSCore",
            dependencies: [
                .product(name: "GuildKitCore", package: "GuildKit"),
                .product(name: "GuildKitNet", package: "GuildKit"),
                .product(name: "GuildKitState", package: "GuildKit"),
                .product(name: "GuildKitData", package: "GuildKit"),
                .product(name: "GuildKitDesign", package: "GuildKit"),
                .product(name: "GuildKitL10n", package: "GuildKit"),
            ],
            path: "Sources/GuildHallIOSCore"
        ),
        .target(
            name: "GuildHallIOSApp",
            dependencies: [
                "GuildHallIOSCore",
                .product(name: "GuildKitCore", package: "GuildKit"),
                .product(name: "GuildKitNet", package: "GuildKit"),
                .product(name: "GuildKitState", package: "GuildKit"),
                .product(name: "GuildKitData", package: "GuildKit"),
                .product(name: "GuildKitDesign", package: "GuildKit"),
                .product(name: "GuildKitL10n", package: "GuildKit"),
            ],
            path: "Sources/GuildHallIOSApp"
        ),
        .testTarget(
            name: "GuildHallIOSTests",
            dependencies: [
                "GuildHallIOSCore",
                "GuildHallIOSApp",
                .product(name: "GuildKitCore", package: "GuildKit"),
                .product(name: "GuildKitNet", package: "GuildKit"),
                .product(name: "GuildKitState", package: "GuildKit"),
                .product(name: "GuildKitData", package: "GuildKit"),
                .product(name: "GuildKitDesign", package: "GuildKit"),
                .product(name: "GuildKitL10n", package: "GuildKit"),
            ],
            path: "Tests/GuildHallIOSTests"
        ),
    ],
    swiftLanguageModes: [.v6]
)
