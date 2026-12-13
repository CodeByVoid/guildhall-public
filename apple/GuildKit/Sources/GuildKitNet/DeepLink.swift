// GuildKitNet — Custom URL scheme (`guildhall://`) deep-link parser & formatter.
// Spec: Master Plan Part 20 R23, C27 ("Deep links"), Dev Plan §14.1 (P21 Feishu touchpoints), WP-140.

import Foundation

/// Canonical routes decoded from `guildhall://` deep links (Master Plan C27).
public enum GuildDeepLinkRoute: Sendable, Hashable, Codable {
    case home
    case thread(id: String, seq: Int64?)
    case project(id: String)
    case projectBoard(projectID: String)
    case backlogItem(id: String)
    case run(id: String)
    case job(id: String)
    case inbox
    case brief(date: String?)
    case settingsSigning
    case settingsPrivacy
    case adminHub(tab: String?)
    case alert(id: String)
    case adminPeople(tab: String?)
    case adminAudit
    case privacy
    case setup
    case authCallback(code: String, state: String?)

    /// Formats a canonical `guildhall://` URL for sharing or opening in a window.
    public var canonicalURL: URL? {
        switch self {
        case .home:
            return URL(string: "guildhall://home")
        case .thread(let id, let seq):
            if let seq {
                return URL(string: "guildhall://thread/\(id)?seq=\(seq)")
            }
            return URL(string: "guildhall://thread/\(id)")
        case .project(let id):
            return URL(string: "guildhall://project/\(id)")
        case .projectBoard(let projectID):
            return URL(string: "guildhall://project/\(projectID)/board")
        case .backlogItem(let id):
            return URL(string: "guildhall://item/\(id)")
        case .run(let id):
            return URL(string: "guildhall://run/\(id)")
        case .job(let id):
            return URL(string: "guildhall://job/\(id)")
        case .inbox:
            return URL(string: "guildhall://inbox")
        case .brief(let date):
            if let date, !date.isEmpty {
                return URL(string: "guildhall://brief/\(date)")
            }
            return URL(string: "guildhall://brief")
        case .settingsSigning:
            return URL(string: "guildhall://settings/signing")
        case .settingsPrivacy:
            return URL(string: "guildhall://settings/privacy")
        case .adminHub(let tab):
            if let tab, !tab.isEmpty {
                return URL(string: "guildhall://admin/hub?tab=\(tab)")
            }
            return URL(string: "guildhall://admin/hub")
        case .alert(let id):
            return URL(string: "guildhall://alert/\(id)")
        case .adminPeople(let tab):
            if let tab, !tab.isEmpty {
                return URL(string: "guildhall://admin/people?tab=\(tab)")
            }
            return URL(string: "guildhall://admin/people")
        case .adminAudit:
            return URL(string: "guildhall://admin/audit")
        case .privacy:
            return URL(string: "guildhall://privacy")
        case .setup:
            return URL(string: "guildhall://setup")
        case .authCallback(let code, let state):
            var comps = URLComponents()
            comps.scheme = GuildDeepLink.scheme
            comps.host = "auth"
            var items = [URLQueryItem(name: "code", value: code)]
            if let state, !state.isEmpty {
                items.append(URLQueryItem(name: "state", value: state))
            }
            comps.queryItems = items
            return comps.url
        }
    }
}

/// Parser for `guildhall://` custom-scheme deep links (R23, Master Plan C27).
/// Returns `nil` for non-`guildhall` schemes; unknown `guildhall://` paths fall back to `.home`.
public enum GuildDeepLink {
    public static let scheme = "guildhall"

    public static func parse(_ urlString: String) -> GuildDeepLinkRoute? {
        guard let url = URL(string: urlString) else { return nil }
        return parse(url)
    }

    public static func parse(_ url: URL) -> GuildDeepLinkRoute? {
        guard let comps = URLComponents(url: url, resolvingAgainstBaseURL: false),
              comps.scheme?.lowercased() == Self.scheme
        else {
            return nil
        }

        var segments: [String] = []
        if let host = comps.host, !host.isEmpty {
            segments.append(host)
        }
        let pathParts = comps.path
            .split(separator: "/")
            .map(String.init)
            .filter { !$0.isEmpty }
        segments.append(contentsOf: pathParts)

        let query = Dictionary(
            (comps.queryItems ?? []).compactMap { item -> (String, String)? in
                guard let value = item.value else { return nil }
                return (item.name.lowercased(), value)
            },
            uniquingKeysWith: { _, latest in latest }
        )

        guard let head = segments.first?.lowercased() else {
            return .home
        }

        switch head {
        case "home":
            return .home

        case "thread":
            guard segments.count >= 2, !segments[1].isEmpty else { return .home }
            let seq = query["seq"].flatMap(Int64.init)
            return .thread(id: segments[1], seq: seq)

        case "project":
            guard segments.count >= 2, !segments[1].isEmpty else { return .home }
            if segments.count >= 3, segments[2].lowercased() == "board" {
                return .projectBoard(projectID: segments[1])
            }
            return .project(id: segments[1])

        case "item":
            guard segments.count >= 2, !segments[1].isEmpty else { return .home }
            return .backlogItem(id: segments[1])

        case "run":
            guard segments.count >= 2, !segments[1].isEmpty else { return .home }
            return .run(id: segments[1])

        case "job":
            guard segments.count >= 2, !segments[1].isEmpty else { return .home }
            return .job(id: segments[1])

        case "inbox":
            return .inbox

        case "brief":
            let date = segments.count >= 2 ? segments[1] : nil
            return .brief(date: date)

        case "settings":
            let sub = segments.count >= 2 ? segments[1].lowercased() : ""
            switch sub {
            case "signing": return .settingsSigning
            case "privacy": return .settingsPrivacy
            default: return .settingsPrivacy
            }

        case "alert":
            guard segments.count >= 2, !segments[1].isEmpty else { return .adminHub(tab: "health") }
            return .alert(id: segments[1])

        case "admin":
            let sub = segments.count >= 2 ? segments[1].lowercased() : "hub"
            switch sub {
            case "hub", "p18":
                return .adminHub(tab: query["tab"]?.lowercased())
            case "nodes":
                return .adminHub(tab: "queue")
            case "walls":
                return .adminHub(tab: "walls")
            case "people":
                return .adminPeople(tab: query["tab"]?.lowercased())
            case "p19":
                if segments.count >= 3 {
                    return .adminPeople(tab: segments[2].lowercased())
                }
                return .adminPeople(tab: query["tab"]?.lowercased())
            case "signing":
                return .adminPeople(tab: "signing")
            case "audit", "p20":
                return .adminAudit
            default:
                return .adminHub(tab: nil)
            }

        case "privacy":
            return .privacy

        case "setup":
            return .setup

        case "auth":
            if let code = query["code"], !code.isEmpty {
                return .authCallback(code: code, state: query["state"])
            }
            return .home

        default:
            return .home
        }
    }
}
