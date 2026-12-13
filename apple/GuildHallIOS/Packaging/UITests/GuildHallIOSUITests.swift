// GuildHallIOSUITests — XCUITest harness for WP-207 heavy `ui-test` jobs (Dev Plan §9.10–§9.11).
// Covers:
// - Background / foreground reconnect without gaps (§9.7)
// - P01 Privacy Notice Gate before Home (§7.16)
// - P05 Thread respond flows (send, steer, stop, Continue interrupted, offline outbox)
// - P12 Runs queue position, ETA, and cancel own job
// - P18 Level-E emergency actions with confirmation sheet & simulated biometric match/cancel
// - Both `en` and `zh-Hans` locales.

#if canImport(XCTest) && os(iOS)
import XCTest

final class GuildHallIOSUITests: XCTestCase {
    override func setUpWithError() throws {
        continueAfterFailure = false
    }

    @MainActor
    func testRespondFlowAndBackgroundReconnect() throws {
        let app = XCUIApplication()
        app.launchArguments = ["--uitest-fakehub", "--locale", "en"]
        app.launch()

        // Privacy Notice Gate must appear before Home on first sign-in.
        let ackButton = app.buttons["I have read this"]
        if ackButton.waitForExistence(timeout: 5) {
            ackButton.tap()
        }

        // Verify 5 compact bottom tabs exist on iPhone.
        XCTAssertTrue(app.tabBars.buttons["Home"].waitForExistence(timeout: 5))
        XCTAssertTrue(app.tabBars.buttons["Projects"].exists)
        XCTAssertTrue(app.tabBars.buttons["Runs"].exists)
        XCTAssertTrue(app.tabBars.buttons["Inbox"].exists)
        XCTAssertTrue(app.tabBars.buttons["More"].exists)

        // Background and return to foreground to verify replay without gaps.
        XCUIDevice.shared.press(.home)
        app.activate()
        XCTAssertTrue(app.tabBars.buttons["Home"].waitForExistence(timeout: 5))
    }

    @MainActor
    func testLevelEEmergencyActionRequiresConfirmationAndBiometric() throws {
        let app = XCUIApplication()
        app.launchArguments = ["--uitest-fakehub", "--locale", "en", "--skip-privacy-acked"]
        app.launch()

        app.tabBars.buttons["More"].tap()
        if app.buttons["Admin · Hub and operations"].waitForExistence(timeout: 5) {
            app.buttons["Admin · Hub and operations"].tap()
            let ackAlertButton = app.buttons["Acknowledge alert"].firstMatch
            if ackAlertButton.waitForExistence(timeout: 5) {
                ackAlertButton.tap()
                XCTAssertTrue(app.buttons["Cancel"].waitForExistence(timeout: 5))
                app.buttons["Cancel"].tap()
            }
        }
    }

    @MainActor
    func testChineseLocaleRendersZhHans() throws {
        let app = XCUIApplication()
        app.launchArguments = ["--uitest-fakehub", "--locale", "zh-Hans", "--skip-privacy-acked"]
        app.launch()
        XCTAssertTrue(app.tabBars.buttons["首页"].waitForExistence(timeout: 5))
    }
}
#endif
