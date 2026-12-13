package com.guildhall.core.net

import java.net.URI
import java.net.URLDecoder
import java.net.URLEncoder

/**
 * Canonical routes decoded from `guildhall://` deep links (Master Plan C27; Dev Plan §10.7, §14.1 P21).
 */
sealed interface GuildDeepLinkRoute {
    data object Home : GuildDeepLinkRoute
    data class Thread(val id: String, val seq: Long? = null) : GuildDeepLinkRoute
    data class NewThread(val projectId: String? = null) : GuildDeepLinkRoute
    data class Project(val id: String) : GuildDeepLinkRoute
    data class ProjectBoard(val projectId: String) : GuildDeepLinkRoute
    data class BacklogItem(val id: String) : GuildDeepLinkRoute
    data class Run(val id: String) : GuildDeepLinkRoute
    data object RunsHistory : GuildDeepLinkRoute
    data class Job(val id: String) : GuildDeepLinkRoute
    data object Inbox : GuildDeepLinkRoute
    data class Search(val query: String? = null) : GuildDeepLinkRoute
    data object Notifications : GuildDeepLinkRoute
    data object TeamDashboard : GuildDeepLinkRoute
    data class TeamDrilldown(val personId: String? = null, val projectId: String? = null) : GuildDeepLinkRoute
    data class Brief(val date: String? = null) : GuildDeepLinkRoute
    data object UsageLedger : GuildDeepLinkRoute
    data class DailyLog(val projectId: String? = null, val date: String? = null) : GuildDeepLinkRoute
    data object Settings : GuildDeepLinkRoute
    data object SettingsSigning : GuildDeepLinkRoute
    data object SettingsPrivacy : GuildDeepLinkRoute
    data class AdminHub(val tab: String? = null) : GuildDeepLinkRoute
    data class Alert(val id: String) : GuildDeepLinkRoute
    data class AdminPeople(val tab: String? = null) : GuildDeepLinkRoute
    data object AdminAudit : GuildDeepLinkRoute
    data class Automations(val projectId: String? = null) : GuildDeepLinkRoute
    data class AutomationBuilder(val id: String) : GuildDeepLinkRoute
    data class Library(val projectId: String? = null) : GuildDeepLinkRoute
    data class StageArchive(val projectId: String? = null) : GuildDeepLinkRoute
    data object Privacy : GuildDeepLinkRoute
    data object Setup : GuildDeepLinkRoute
    data class AuthCallback(val code: String, val state: String? = null) : GuildDeepLinkRoute
}

/**
 * Pure JVM parser & formatter for `guildhall://` custom-scheme deep links (R23, Master Plan C27).
 * Returns `null` for non-`guildhall` schemes; unknown `guildhall://` paths fall back to [GuildDeepLinkRoute.Home].
 */
object DeepLinkRouter {
    const val SCHEME: String = "guildhall"

    fun parse(urlString: String?): GuildDeepLinkRoute? {
        if (urlString.isNullOrBlank()) return null
        val uri = runCatching { URI(urlString.trim()) }.getOrNull() ?: return null
        if (!SCHEME.equals(uri.scheme, ignoreCase = true)) return null

        val segments = buildList {
            val host = uri.host?.takeIf { it.isNotEmpty() }
                ?: uri.authority?.substringBefore('@')?.substringBefore(':')?.takeIf { it.isNotEmpty() }
            if (host != null) add(host)
            val pathParts = uri.rawPath.orEmpty()
                .split('/')
                .filter { it.isNotEmpty() }
                .map { URLDecoder.decode(it, Charsets.UTF_8) }
            addAll(pathParts)
        }

        val query = parseQuery(uri.rawQuery)
        val head = segments.firstOrNull()?.lowercase() ?: return GuildDeepLinkRoute.Home

        return when (head) {
            "home" -> GuildDeepLinkRoute.Home
            "thread" -> {
                val id = segments.getOrNull(1)?.takeIf { it.isNotEmpty() } ?: return GuildDeepLinkRoute.Home
                if (id.equals("new", ignoreCase = true)) {
                    GuildDeepLinkRoute.NewThread(projectId = query["project"]?.takeIf { it.isNotEmpty() })
                } else {
                    GuildDeepLinkRoute.Thread(id = id, seq = query["seq"]?.toLongOrNull())
                }
            }
            "new-thread" -> GuildDeepLinkRoute.NewThread(projectId = query["project"]?.takeIf { it.isNotEmpty() })
            "project" -> {
                val id = segments.getOrNull(1)?.takeIf { it.isNotEmpty() } ?: return GuildDeepLinkRoute.Home
                when (segments.getOrNull(2)?.lowercase()) {
                    "board" -> GuildDeepLinkRoute.ProjectBoard(projectId = id)
                    "archive" -> GuildDeepLinkRoute.StageArchive(projectId = id)
                    "new-thread" -> GuildDeepLinkRoute.NewThread(projectId = id)
                    else -> GuildDeepLinkRoute.Project(id = id)
                }
            }
            "item" -> {
                val id = segments.getOrNull(1)?.takeIf { it.isNotEmpty() } ?: return GuildDeepLinkRoute.Home
                GuildDeepLinkRoute.BacklogItem(id = id)
            }
            "run" -> {
                val id = segments.getOrNull(1)?.takeIf { it.isNotEmpty() } ?: return GuildDeepLinkRoute.Home
                GuildDeepLinkRoute.Run(id = id)
            }
            "runs" -> GuildDeepLinkRoute.RunsHistory
            "job" -> {
                val id = segments.getOrNull(1)?.takeIf { it.isNotEmpty() } ?: return GuildDeepLinkRoute.Home
                GuildDeepLinkRoute.Job(id = id)
            }
            "inbox" -> GuildDeepLinkRoute.Inbox
            "search" -> GuildDeepLinkRoute.Search(query = query["q"]?.takeIf { it.isNotEmpty() })
            "notifications" -> GuildDeepLinkRoute.Notifications
            "team" -> when (segments.getOrNull(1)?.lowercase()) {
                "drilldown" -> GuildDeepLinkRoute.TeamDrilldown(
                    personId = query["person"]?.takeIf { it.isNotEmpty() },
                    projectId = query["project"]?.takeIf { it.isNotEmpty() },
                )
                else -> GuildDeepLinkRoute.TeamDashboard
            }
            "brief" -> GuildDeepLinkRoute.Brief(date = segments.getOrNull(1)?.takeIf { it.isNotEmpty() })
            "ledger" -> GuildDeepLinkRoute.UsageLedger
            "daily-log", "dailylog" -> GuildDeepLinkRoute.DailyLog(
                projectId = query["project"]?.takeIf { it.isNotEmpty() },
                date = segments.getOrNull(1)?.takeIf { it.isNotEmpty() } ?: query["date"]?.takeIf { it.isNotEmpty() },
            )
            "settings" -> when (segments.getOrNull(1)?.lowercase()) {
                "signing" -> GuildDeepLinkRoute.SettingsSigning
                "privacy" -> GuildDeepLinkRoute.SettingsPrivacy
                null -> GuildDeepLinkRoute.Settings
                else -> GuildDeepLinkRoute.SettingsPrivacy
            }
            "automations" -> GuildDeepLinkRoute.Automations(projectId = query["project"]?.takeIf { it.isNotEmpty() })
            "automation" -> {
                val id = segments.getOrNull(1)?.takeIf { it.isNotEmpty() } ?: return GuildDeepLinkRoute.Automations()
                GuildDeepLinkRoute.AutomationBuilder(id = id)
            }
            "library" -> GuildDeepLinkRoute.Library(projectId = query["project"]?.takeIf { it.isNotEmpty() })
            "archive" -> GuildDeepLinkRoute.StageArchive(
                projectId = segments.getOrNull(1)?.takeIf { it.isNotEmpty() } ?: query["project"]?.takeIf { it.isNotEmpty() },
            )
            "alert" -> {
                val id = segments.getOrNull(1)?.takeIf { it.isNotEmpty() }
                    ?: return GuildDeepLinkRoute.AdminHub(tab = "health")
                GuildDeepLinkRoute.Alert(id = id)
            }
            "admin" -> when (segments.getOrNull(1)?.lowercase() ?: "hub") {
                "hub", "p18" -> GuildDeepLinkRoute.AdminHub(tab = query["tab"]?.lowercase())
                "nodes" -> GuildDeepLinkRoute.AdminHub(tab = "queue")
                "walls" -> GuildDeepLinkRoute.AdminHub(tab = "walls")
                "people" -> GuildDeepLinkRoute.AdminPeople(tab = query["tab"]?.lowercase())
                "p19" -> {
                    val tab = segments.getOrNull(2)?.lowercase() ?: query["tab"]?.lowercase()
                    GuildDeepLinkRoute.AdminPeople(tab = tab)
                }
                "signing" -> GuildDeepLinkRoute.AdminPeople(tab = "signing")
                "audit", "p20" -> GuildDeepLinkRoute.AdminAudit
                else -> GuildDeepLinkRoute.AdminHub(tab = null)
            }
            "privacy" -> GuildDeepLinkRoute.Privacy
            "setup" -> GuildDeepLinkRoute.Setup
            "auth" -> {
                val code = query["code"]?.takeIf { it.isNotEmpty() } ?: return GuildDeepLinkRoute.Home
                GuildDeepLinkRoute.AuthCallback(code = code, state = query["state"]?.takeIf { it.isNotEmpty() })
            }
            else -> GuildDeepLinkRoute.Home
        }
    }

    fun format(route: GuildDeepLinkRoute): String = when (route) {
        GuildDeepLinkRoute.Home -> "guildhall://home"
        is GuildDeepLinkRoute.Thread -> if (route.seq != null) {
            "guildhall://thread/${route.id}?seq=${route.seq}"
        } else {
            "guildhall://thread/${route.id}"
        }
        is GuildDeepLinkRoute.NewThread -> if (!route.projectId.isNullOrEmpty()) {
            "guildhall://project/${route.projectId}/new-thread"
        } else {
            "guildhall://new-thread"
        }
        is GuildDeepLinkRoute.Project -> "guildhall://project/${route.id}"
        is GuildDeepLinkRoute.ProjectBoard -> "guildhall://project/${route.projectId}/board"
        is GuildDeepLinkRoute.BacklogItem -> "guildhall://item/${route.id}"
        is GuildDeepLinkRoute.Run -> "guildhall://run/${route.id}"
        GuildDeepLinkRoute.RunsHistory -> "guildhall://runs"
        is GuildDeepLinkRoute.Job -> "guildhall://job/${route.id}"
        GuildDeepLinkRoute.Inbox -> "guildhall://inbox"
        is GuildDeepLinkRoute.Search -> if (!route.query.isNullOrEmpty()) {
            "guildhall://search?q=${URLEncoder.encode(route.query, Charsets.UTF_8)}"
        } else {
            "guildhall://search"
        }
        GuildDeepLinkRoute.Notifications -> "guildhall://notifications"
        GuildDeepLinkRoute.TeamDashboard -> "guildhall://team"
        is GuildDeepLinkRoute.TeamDrilldown -> buildString {
            append("guildhall://team/drilldown")
            val params = buildList {
                if (!route.personId.isNullOrEmpty()) add("person=${URLEncoder.encode(route.personId, Charsets.UTF_8)}")
                if (!route.projectId.isNullOrEmpty()) add("project=${URLEncoder.encode(route.projectId, Charsets.UTF_8)}")
            }
            if (params.isNotEmpty()) append("?").append(params.joinToString("&"))
        }
        is GuildDeepLinkRoute.Brief -> if (!route.date.isNullOrEmpty()) {
            "guildhall://brief/${route.date}"
        } else {
            "guildhall://brief"
        }
        GuildDeepLinkRoute.UsageLedger -> "guildhall://ledger"
        is GuildDeepLinkRoute.DailyLog -> buildString {
            append("guildhall://daily-log")
            if (!route.date.isNullOrEmpty()) append("/${route.date}")
            if (!route.projectId.isNullOrEmpty()) append("?project=${URLEncoder.encode(route.projectId, Charsets.UTF_8)}")
        }
        GuildDeepLinkRoute.Settings -> "guildhall://settings"
        GuildDeepLinkRoute.SettingsSigning -> "guildhall://settings/signing"
        GuildDeepLinkRoute.SettingsPrivacy -> "guildhall://settings/privacy"
        is GuildDeepLinkRoute.AdminHub -> if (!route.tab.isNullOrEmpty()) {
            "guildhall://admin/hub?tab=${route.tab}"
        } else {
            "guildhall://admin/hub"
        }
        is GuildDeepLinkRoute.Alert -> "guildhall://alert/${route.id}"
        is GuildDeepLinkRoute.AdminPeople -> if (!route.tab.isNullOrEmpty()) {
            "guildhall://admin/people?tab=${route.tab}"
        } else {
            "guildhall://admin/people"
        }
        GuildDeepLinkRoute.AdminAudit -> "guildhall://admin/audit"
        is GuildDeepLinkRoute.Automations -> if (!route.projectId.isNullOrEmpty()) {
            "guildhall://automations?project=${URLEncoder.encode(route.projectId, Charsets.UTF_8)}"
        } else {
            "guildhall://automations"
        }
        is GuildDeepLinkRoute.AutomationBuilder -> "guildhall://automation/${route.id}"
        is GuildDeepLinkRoute.Library -> if (!route.projectId.isNullOrEmpty()) {
            "guildhall://library?project=${URLEncoder.encode(route.projectId, Charsets.UTF_8)}"
        } else {
            "guildhall://library"
        }
        is GuildDeepLinkRoute.StageArchive -> if (!route.projectId.isNullOrEmpty()) {
            "guildhall://project/${route.projectId}/archive"
        } else {
            "guildhall://archive"
        }
        GuildDeepLinkRoute.Privacy -> "guildhall://privacy"
        GuildDeepLinkRoute.Setup -> "guildhall://setup"
        is GuildDeepLinkRoute.AuthCallback -> buildString {
            append("guildhall://auth?code=")
            append(URLEncoder.encode(route.code, Charsets.UTF_8))
            if (!route.state.isNullOrEmpty()) {
                append("&state=")
                append(URLEncoder.encode(route.state, Charsets.UTF_8))
            }
        }
    }

    private fun parseQuery(rawQuery: String?): Map<String, String> {
        if (rawQuery.isNullOrEmpty()) return emptyMap()
        val result = LinkedHashMap<String, String>()
        for (pair in rawQuery.split('&')) {
            if (pair.isEmpty()) continue
            val eq = pair.indexOf('=')
            val key = if (eq >= 0) pair.substring(0, eq) else pair
            val value = if (eq >= 0) pair.substring(eq + 1) else ""
            val decodedKey = URLDecoder.decode(key, Charsets.UTF_8).lowercase()
            val decodedVal = URLDecoder.decode(value, Charsets.UTF_8)
            result[decodedKey] = decodedVal
        }
        return result
    }
}
