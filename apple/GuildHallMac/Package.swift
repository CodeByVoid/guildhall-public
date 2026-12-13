// swift-tools-version: 6.0
// GuildHallMac: native macOS SwiftUI client — Shell, P01 Sign in + Privacy Gate, P28 First-run setup.
// Spec: Dev Plan §7.1–§7.7, §7.13, §7.16, §7.18, §14.1, WP-025, WP-140; Master Plan Part 20 C27–C28.

import PackageDescription

let package = Package(
    name: "GuildHallMac",
    defaultLocalization: "en",
    platforms: [
        .macOS(.v15),
    ],
    products: [
        .library(name: "GuildHallMacCore", targets: ["GuildHallMacCore"]),
        .executable(name: "GuildHallMac", targets: ["GuildHallMac"]),
    ],
    dependencies: [
        .package(path: "../GuildKit"),
    ],
    targets: [
        .target(
            name: "GuildHallMacCore",
            dependencies: [
                .product(name: "GuildKitCore", package: "GuildKit"),
                .product(name: "GuildKitNet", package: "GuildKit"),
                .product(name: "GuildKitState", package: "GuildKit"),
                .product(name: "GuildKitData", package: "GuildKit"),
                .product(name: "GuildKitDesign", package: "GuildKit"),
                .product(name: "GuildKitL10n", package: "GuildKit"),
            ],
            path: "Sources/GuildHallMacCore"
        ),
        .executableTarget(
            name: "GuildHallMac",
            dependencies: [
                "GuildHallMacCore",
                .product(name: "GuildKitCore", package: "GuildKit"),
                .product(name: "GuildKitNet", package: "GuildKit"),
                .product(name: "GuildKitState", package: "GuildKit"),
                .product(name: "GuildKitData", package: "GuildKit"),
                .product(name: "GuildKitDesign", package: "GuildKit"),
                .product(name: "GuildKitL10n", package: "GuildKit"),
            ],
            path: "Sources/GuildHallMac"
        ),
        .testTarget(
            name: "GuildHallMacTests",
            dependencies: [
                "GuildHallMacCore",
                .product(name: "GuildKitCore", package: "GuildKit"),
                .product(name: "GuildKitNet", package: "GuildKit"),
                .product(name: "GuildKitState", package: "GuildKit"),
                .product(name: "GuildKitData", package: "GuildKit"),
                .product(name: "GuildKitDesign", package: "GuildKit"),
                .product(name: "GuildKitL10n", package: "GuildKit"),
            ],
            path: "Tests/GuildHallMacTests"
        ),
    ],
    swiftLanguageModes: [.v6]
)
