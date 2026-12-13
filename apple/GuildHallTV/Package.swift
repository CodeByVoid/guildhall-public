// swift-tools-version: 6.0
// GuildHallTV: native tvOS TV wall app (P27) + WP-312 packaging pre-check.
// Spec: Dev Plan §12.1–§12.13, WP-310, WP-312; Master Plan Part 20 C33, Part 22, R1, R22, R51, D2.

import PackageDescription

let package = Package(
    name: "GuildHallTV",
    defaultLocalization: "en",
    platforms: [
        .macOS(.v15),
        .tvOS(.v18),
    ],
    products: [
        .library(name: "GuildHallTVCore", targets: ["GuildHallTVCore"]),
        .executable(name: "GuildHallTV", targets: ["GuildHallTV"]),
    ],
    dependencies: [
        .package(path: "../GuildKit"),
    ],
    targets: [
        .target(
            name: "GuildHallTVCore",
            dependencies: [
                .product(name: "GuildKitCore", package: "GuildKit"),
                .product(name: "GuildKitNet", package: "GuildKit"),
                .product(name: "GuildKitState", package: "GuildKit"),
                .product(name: "GuildKitData", package: "GuildKit"),
                .product(name: "GuildKitDesign", package: "GuildKit"),
                .product(name: "GuildKitL10n", package: "GuildKit"),
            ],
            path: "Sources/GuildHallTVCore"
        ),
        .executableTarget(
            name: "GuildHallTV",
            dependencies: [
                "GuildHallTVCore",
                .product(name: "GuildKitCore", package: "GuildKit"),
                .product(name: "GuildKitNet", package: "GuildKit"),
                .product(name: "GuildKitState", package: "GuildKit"),
                .product(name: "GuildKitData", package: "GuildKit"),
                .product(name: "GuildKitDesign", package: "GuildKit"),
                .product(name: "GuildKitL10n", package: "GuildKit"),
            ],
            path: "Sources/GuildHallTV"
        ),
        .testTarget(
            name: "GuildHallTVTests",
            dependencies: [
                "GuildHallTVCore",
                .product(name: "GuildKitCore", package: "GuildKit"),
                .product(name: "GuildKitNet", package: "GuildKit"),
                .product(name: "GuildKitState", package: "GuildKit"),
                .product(name: "GuildKitData", package: "GuildKit"),
                .product(name: "GuildKitDesign", package: "GuildKit"),
                .product(name: "GuildKitL10n", package: "GuildKit"),
            ],
            path: "Tests/GuildHallTVTests"
        ),
    ],
    swiftLanguageModes: [.v6]
)
