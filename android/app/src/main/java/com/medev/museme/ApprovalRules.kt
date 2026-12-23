package com.medev.museme

import android.content.Context
import org.json.JSONArray
import org.json.JSONObject
import java.io.File
import java.util.UUID

/**
 * Flexible approval (v0.4.0): exact-match remembered decisions.
 *
 * A rule is category + exact target only — no wildcards, no
 * prefixes, no "similar" matching. For a launch the target is the
 * exact package; for clipboard the target is the SHA-256 of the
 * exact text (the text itself is never stored); for a command-like
 * target the caller passes the SHA-256 of the exact command.
 * Rules live only on this phone (app-private file for "always",
 * memory only for "session"), are never synced, and can only be
 * created by a physical tap on the consent card (overlay or
 * activity) — never from the notification shade and never by
 * the network client.
 *
 * Never-remember categories always get a fresh card with the
 * 800 ms guard, even if a (forged/stale) rule for them exists on
 * disk: the check below refuses to match them at all.
 */
object ApprovalCategories {
    const val LAUNCH = "launch"
    const val CLIPBOARD_WRITE = "clipboard_write"
    const val FS_READ = "fs_read"
    const val FS_WRITE = "fs_write"
    const val SCREENSHOT = "screenshot"
    // Never remember (hard-coded, spec v1.2):
    const val ELEVATION = "elevation"
    const val DELETE = "delete"
    const val GIT_PUSH = "git_push"
    const val CONTROL_START = "control_start"
    const val PAIRING = "pairing"
    const val CREDENTIAL = "credential"
    const val OUTSIDE_ROOTS = "outside_roots"
    const val INSTALL = "install"

    val NEVER_REMEMBER: Set<String> = setOf(
        ELEVATION, DELETE, GIT_PUSH, CONTROL_START, PAIRING,
        CREDENTIAL, OUTSIDE_ROOTS, INSTALL,
    )

    /** Categories a remembered rule may ever apply to. */
    val REMEMBERABLE: Set<String> = setOf(
        LAUNCH, CLIPBOARD_WRITE, FS_READ, FS_WRITE, SCREENSHOT,
    )

    fun isRememberable(category: String): Boolean =
        category in REMEMBERABLE && category !in NEVER_REMEMBER
}

/** What the user tapped on the consent card. */
enum class ConsentChoice(val wire: String, val approved: Boolean) {
    APPROVE_ONCE("approve_once", true),
    APPROVE_SESSION("approve_session", true),
    APPROVE_ALWAYS("approve_always", true),
    /** Session-scoped, expires after 1 hour (v0.4.1 dropdown). */
    APPROVE_1H("approve_1h", true),
    /** Session-scoped, next 5 uses only (v0.4.1 dropdown). */
    APPROVE_NEXT5("approve_next5", true),
    /** Legacy v0.4.0 combined limit (1 hour, max 5 uses). No
     *  longer offered in the UI; kept so old wire values and
     *  rules created from them still parse/decide. */
    APPROVE_LIMITED("approve_limited", true),
    DENY_ONCE("deny_once", false),
    DENY_ALWAYS("deny_always", false),
    DENY_PAUSE("deny_pause", false),
    SNOOZE("snooze", false),
    ;

    /** Creates a remembered rule (card surfaces only). */
    val createsRule: Boolean
        get() = this in setOf(
            APPROVE_SESSION, APPROVE_ALWAYS, APPROVE_1H,
            APPROVE_NEXT5, APPROVE_LIMITED, DENY_ALWAYS,
        )

    companion object {
        fun fromWire(wire: String?): ConsentChoice? =
            entries.firstOrNull { it.wire == wire }
    }
}

/** Client-visible result types (spec v1.2), sent in responses. */
object ConsentResult {
    const val APPROVED_ONCE = "approved_once"
    const val APPROVED_BY_RULE = "approved_by_rule"
    const val DENIED_ONCE = "denied_once"
    const val DENIED_ALWAYS = "denied_always"
    const val SNOOZED = "snoozed"

    fun forChoice(choice: ConsentChoice): String = when (choice) {
        ConsentChoice.APPROVE_ONCE,
        ConsentChoice.APPROVE_SESSION,
        ConsentChoice.APPROVE_ALWAYS,
        ConsentChoice.APPROVE_1H,
        ConsentChoice.APPROVE_NEXT5,
        ConsentChoice.APPROVE_LIMITED,
        -> APPROVED_ONCE
        ConsentChoice.DENY_ONCE, ConsentChoice.DENY_PAUSE -> DENIED_ONCE
        ConsentChoice.DENY_ALWAYS -> DENIED_ALWAYS
        ConsentChoice.SNOOZE -> SNOOZED
    }
}

/**
 * The exact thing a consent request is about. [target] is the
 * exact-match key material (package name, or a SHA-256 hex the
 * caller computed over the exact text/command); [display] is the
 * human label shown in the rules manager and audit (never secret
 * content — clipboard shows hash prefix + length only).
 */
data class RuleTarget(
    val category: String,
    val target: String,
    val display: String,
    /**
     * Force the consent card every time even when [category]
     * is generally rememberable. Set only by [neverRemember].
     */
    val forceAsk: Boolean = false,
) {
    /** Stable exact-match hash: category + target, nothing fuzzy. */
    val targetHash: String
        get() = Proto.sha256Hex(
            "$category\n$target".toByteArray(Charsets.UTF_8),
        )

    val rememberable: Boolean
        get() = !forceAsk && ApprovalCategories.isRememberable(category)

    companion object {
        fun launch(pkg: String, label: String): RuleTarget =
            RuleTarget(ApprovalCategories.LAUNCH, pkg, "Launch $label ($pkg)")

        fun clipboardWrite(text: String): RuleTarget {
            val hash = Proto.sha256Hex(text.toByteArray(Charsets.UTF_8))
            return RuleTarget(
                ApprovalCategories.CLIPBOARD_WRITE,
                hash,
                "Set clipboard: exact text sha256=${hash.take(12)}… " +
                    "len=${text.length}",
            )
        }

        /** Command-like exact target: hash of the exact command. */
        fun command(category: String, exactCommand: String, display: String): RuleTarget =
            RuleTarget(
                category,
                Proto.sha256Hex(exactCommand.toByteArray(Charsets.UTF_8)),
                display,
            )

        fun neverRemember(category: String, display: String): RuleTarget =
            RuleTarget(category, category, display, forceAsk = true)
    }
}

enum class RuleDecision { ALLOW, DENY }
enum class RuleScope { SESSION, ALWAYS }

data class ApprovalRule(
    val id: String,
    val category: String,
    val targetHash: String,
    val display: String,
    val decision: RuleDecision,
    val scope: RuleScope,
    val createdAtMs: Long,
    val createdBySurface: String,
    /** 0 = no expiry beyond the scope itself. */
    val expiresAtMs: Long,
    /** 0 = unlimited uses (still bounded by expiry/scope). */
    val maxUses: Int,
    var useCount: Int = 0,
    var lastUsedAtMs: Long = 0L,
) {
    fun isExpired(nowMs: Long): Boolean =
        (expiresAtMs > 0 && nowMs >= expiresAtMs) ||
            (maxUses > 0 && useCount >= maxUses)

    fun matches(target: RuleTarget): Boolean =
        category == target.category && targetHash == target.targetHash

    fun toJson(): JSONObject = JSONObject()
        .put("id", id)
        .put("category", category)
        .put("target_hash", targetHash)
        .put("display", display)
        .put("decision", decision.name.lowercase())
        .put("scope", scope.name.lowercase())
        .put("created_at_ms", createdAtMs)
        .put("created_by", createdBySurface)
        .put("expires_at_ms", expiresAtMs)
        .put("max_uses", maxUses)
        .put("use_count", useCount)
        .put("last_used_at_ms", lastUsedAtMs)

    companion object {
        fun fromJson(json: JSONObject): ApprovalRule? {
            val category = json.optString("category")
            // A rule file naming a never-remember category is
            // ignored on load, not honoured.
            if (!ApprovalCategories.isRememberable(category)) return null
            val decision = when (json.optString("decision")) {
                "allow" -> RuleDecision.ALLOW
                "deny" -> RuleDecision.DENY
                else -> return null
            }
            val id = json.optString("id")
            val targetHash = json.optString("target_hash")
            if (id.isEmpty() || targetHash.length != 64) return null
            return ApprovalRule(
                id = id,
                category = category,
                targetHash = targetHash,
                display = json.optString("display"),
                decision = decision,
                scope = RuleScope.ALWAYS, // only ALWAYS is persisted
                createdAtMs = json.optLong("created_at_ms"),
                createdBySurface = json.optString("created_by"),
                expiresAtMs = json.optLong("expires_at_ms"),
                maxUses = json.optInt("max_uses"),
                useCount = json.optInt("use_count"),
                lastUsedAtMs = json.optLong("last_used_at_ms"),
            )
        }
    }
}

/** Outcome of checking a request against the rules. */
sealed class RuleCheck {
    data class Allow(val rule: ApprovalRule) : RuleCheck()
    data class Deny(val rule: ApprovalRule) : RuleCheck()
    data class Snoozed(val untilMs: Long) : RuleCheck()
    data object Ask : RuleCheck()
}

/**
 * Pure rule-engine core (no Android, no I/O) so exact match,
 * expiry, max-uses, deny-always, session scope, snooze and the
 * never-remember list are unit-tested on the JVM. The Android
 * store below owns persistence + audit and delegates matching
 * here. [onEvent] receives audit events: created/used/expired/
 * revoked/snoozed with an audit-safe detail string.
 */
class RuleEngine(
    private val onEvent: (event: String, detail: String, result: String) -> Unit =
        { _, _, _ -> },
) {
    private val rules = mutableListOf<ApprovalRule>()
    private val snoozes = mutableMapOf<String, Long>() // targetHash -> untilMs

    @Synchronized
    fun all(): List<ApprovalRule> = rules.toList()

    @Synchronized
    fun loadPersisted(loaded: List<ApprovalRule>) {
        rules.removeAll { it.scope == RuleScope.ALWAYS }
        rules.addAll(loaded.filter { ApprovalCategories.isRememberable(it.category) })
    }

    /**
     * Create a rule from a card choice. Returns null (and creates
     * nothing) for never-remember categories, once-only choices,
     * and forbidden surfaces: only a physical tap on a consent
     * card (overlay or activity) can create a rule.
     */
    @Synchronized
    fun createFromChoice(
        target: RuleTarget,
        choice: ConsentChoice,
        surface: String,
        nowMs: Long,
    ): ApprovalRule? {
        if (!choice.createsRule) return null
        if (!target.rememberable) return null
        if (surface !in CARD_SURFACES) return null
        val (decision, scope, expiresAtMs, maxUses) = when (choice) {
            ConsentChoice.APPROVE_SESSION -> RuleSpec(
                RuleDecision.ALLOW, RuleScope.SESSION, 0L, 0,
            )
            ConsentChoice.APPROVE_ALWAYS -> RuleSpec(
                RuleDecision.ALLOW, RuleScope.ALWAYS,
                nowMs + DEFAULT_EXPIRY_MS, 0,
            )
            ConsentChoice.APPROVE_1H -> RuleSpec(
                RuleDecision.ALLOW, RuleScope.SESSION,
                nowMs + LIMITED_EXPIRY_MS, 0,
            )
            ConsentChoice.APPROVE_NEXT5 -> RuleSpec(
                RuleDecision.ALLOW, RuleScope.SESSION,
                0L, LIMITED_MAX_USES,
            )
            ConsentChoice.APPROVE_LIMITED -> RuleSpec(
                RuleDecision.ALLOW, RuleScope.SESSION,
                nowMs + LIMITED_EXPIRY_MS, LIMITED_MAX_USES,
            )
            ConsentChoice.DENY_ALWAYS -> RuleSpec(
                RuleDecision.DENY, RuleScope.ALWAYS,
                nowMs + DEFAULT_EXPIRY_MS, 0,
            )
            else -> return null
        }
        // One rule per exact target: the newest decision replaces
        // any older allow/deny for the same thing.
        rules.removeAll { it.matches(target) }
        snoozes.remove(target.targetHash)
        val rule = ApprovalRule(
            id = UUID.randomUUID().toString(),
            category = target.category,
            targetHash = target.targetHash,
            display = target.display,
            decision = decision,
            scope = scope,
            createdAtMs = nowMs,
            createdBySurface = surface,
            expiresAtMs = expiresAtMs,
            maxUses = maxUses,
        )
        rules.add(rule)
        onEvent(
            "approval_rule_created",
            auditDetail(rule),
            "scope=${scope.name.lowercase()} decision=" +
                "${decision.name.lowercase()} surface=$surface",
        )
        return rule
    }

    private data class RuleSpec(
        val decision: RuleDecision,
        val scope: RuleScope,
        val expiresAtMs: Long,
        val maxUses: Int,
    )

    /**
     * Check [target] before showing a card. [surface] is who is
     * asking: only the signed network surface may use a
     * remembered approval to skip consent; every other surface
     * always asks. Expired/exhausted rules are pruned + audited
     * here.
     */
    @Synchronized
    fun check(target: RuleTarget, surface: String, nowMs: Long): RuleCheck {
        if (!target.rememberable) return RuleCheck.Ask
        if (surface != SURFACE_NETWORK) return RuleCheck.Ask
        pruneExpired(nowMs)
        val snoozeUntil = snoozes[target.targetHash]
        if (snoozeUntil != null) {
            if (nowMs < snoozeUntil) return RuleCheck.Snoozed(snoozeUntil)
            snoozes.remove(target.targetHash)
        }
        val rule = rules.firstOrNull { it.matches(target) }
            ?: return RuleCheck.Ask
        rule.useCount++
        rule.lastUsedAtMs = nowMs
        onEvent(
            "approval_rule_used",
            auditDetail(rule),
            "decision=${rule.decision.name.lowercase()} " +
                "uses=${rule.useCount}" +
                if (rule.maxUses > 0) "/${rule.maxUses}" else "",
        )
        // A rule that just exhausted its max uses expires now, so
        // the next identical request asks again.
        if (rule.isExpired(nowMs)) {
            rules.remove(rule)
            onEvent("approval_rule_expired", auditDetail(rule), "max uses reached")
        }
        return if (rule.decision == RuleDecision.ALLOW) {
            RuleCheck.Allow(rule)
        } else {
            RuleCheck.Deny(rule)
        }
    }

    /** "Ask me later": exact target snoozed, no card until expiry. */
    @Synchronized
    fun snooze(target: RuleTarget, surface: String, nowMs: Long): Long? {
        if (!target.rememberable) return null
        if (surface !in CARD_SURFACES) return null
        val until = nowMs + SNOOZE_MS
        snoozes[target.targetHash] = until
        onEvent(
            "approval_snoozed",
            "category=${target.category} target_sha256=${target.targetHash} " +
                "display=${target.display}",
            "until=${Proto.rfc3339(until)} surface=$surface",
        )
        return until
    }

    @Synchronized
    fun snoozedCount(nowMs: Long): Int {
        snoozes.entries.removeAll { nowMs >= it.value }
        return snoozes.size
    }

    @Synchronized
    fun clearSnoozes(): Int {
        val count = snoozes.size
        snoozes.clear()
        return count
    }

    /** Session rules die with the agent session (restart/stop). */
    @Synchronized
    fun clearSessionRules(reason: String): Int {
        val session = rules.filter { it.scope == RuleScope.SESSION }
        rules.removeAll(session)
        for (rule in session) {
            onEvent("approval_rule_expired", auditDetail(rule), reason)
        }
        return session.size
    }

    @Synchronized
    fun revoke(id: String): ApprovalRule? {
        val rule = rules.firstOrNull { it.id == id } ?: return null
        rules.remove(rule)
        onEvent("approval_rule_revoked", auditDetail(rule), "revoked from app")
        return rule
    }

    @Synchronized
    fun revokeAll(): Int {
        val count = rules.size
        for (rule in rules) {
            onEvent("approval_rule_revoked", auditDetail(rule), "revoke all from app")
        }
        rules.clear()
        snoozes.clear()
        return count
    }

    @Synchronized
    fun pruneExpired(nowMs: Long): Int {
        val expired = rules.filter { it.isExpired(nowMs) }
        rules.removeAll(expired)
        for (rule in expired) {
            onEvent(
                "approval_rule_expired", auditDetail(rule),
                "expired uses=${rule.useCount}" +
                    if (rule.maxUses > 0) "/${rule.maxUses}" else "",
            )
        }
        return expired.size
    }

    fun auditDetail(rule: ApprovalRule): String =
        "rule=${rule.id} category=${rule.category} " +
            "target_sha256=${rule.targetHash} display=${rule.display}"

    companion object {
        const val SURFACE_OVERLAY = "overlay"
        const val SURFACE_ACTIVITY = "activity"
        const val SURFACE_NOTIFICATION = "notification"
        const val SURFACE_NETWORK = "network"
        val CARD_SURFACES = setOf(SURFACE_OVERLAY, SURFACE_ACTIVITY)

        /** "Always" still expires: 30 days, renewable by re-approving. */
        const val DEFAULT_EXPIRY_MS = 30L * 24 * 60 * 60 * 1000
        const val LIMITED_EXPIRY_MS = 60L * 60 * 1000 // 1 hour
        const val LIMITED_MAX_USES = 5
        const val SNOOZE_MS = 5L * 60 * 1000
    }
}

/**
 * Android store: ALWAYS rules persisted in app-private storage
 * (approval-rules.json, allowBackup=false), SESSION rules and
 * snoozes in memory only. Every creation/use/expiry/revocation
 * lands in the hash-chained audit log. Local only, never synced.
 */
object ApprovalRuleStore {
    private var engine: RuleEngine? = null
    private var file: File? = null

    @Synchronized
    private fun engine(ctx: Context): RuleEngine {
        engine?.let { return it }
        val appCtx = ctx.applicationContext
        val audit = AuditLog.get(appCtx)
        val created = RuleEngine { event, detail, result ->
            audit.log(event, detail, result)
        }
        val rulesFile = File(appCtx.filesDir, "approval-rules.json")
        file = rulesFile
        val loaded = try {
            if (rulesFile.exists()) {
                val array = JSONArray(rulesFile.readText(Charsets.UTF_8))
                (0 until array.length()).mapNotNull {
                    array.optJSONObject(it)?.let { json ->
                        ApprovalRule.fromJson(json)
                    }
                }
            } else {
                emptyList()
            }
        } catch (e: Exception) {
            // A corrupt rules file must fail closed: no rules,
            // prompt every time (never guess an approval).
            audit.log(
                "approval_rules", "load",
                "error: ${e.javaClass.simpleName}; starting with no rules",
            )
            emptyList()
        }
        created.loadPersisted(loaded)
        created.pruneExpired(System.currentTimeMillis())
        engine = created
        persistLocked(created)
        return created
    }

    private fun persistLocked(eng: RuleEngine) {
        val target = file ?: return
        try {
            val array = JSONArray()
            for (rule in eng.all()) {
                if (rule.scope == RuleScope.ALWAYS) array.put(rule.toJson())
            }
            // Write-then-rename so a kill mid-write cannot leave a
            // half-written rules file.
            val tmp = File(target.parentFile, target.name + ".tmp")
            tmp.writeText(array.toString(), Charsets.UTF_8)
            if (!tmp.renameTo(target)) {
                target.writeText(array.toString(), Charsets.UTF_8)
                tmp.delete()
            }
        } catch (e: Exception) {
            // Persistence failure: rules still work this session;
            // the audit trail shows creation either way.
        }
    }

    @Synchronized
    fun check(ctx: Context, target: RuleTarget, surface: String): RuleCheck {
        val eng = engine(ctx)
        val result = eng.check(target, surface, System.currentTimeMillis())
        persistLocked(eng) // use count / last-used / pruning
        return result
    }

    @Synchronized
    fun createFromChoice(
        ctx: Context,
        target: RuleTarget,
        choice: ConsentChoice,
        surface: String,
    ): ApprovalRule? {
        val eng = engine(ctx)
        val rule = eng.createFromChoice(
            target, choice, surface, System.currentTimeMillis(),
        )
        if (rule != null) persistLocked(eng)
        return rule
    }

    @Synchronized
    fun snooze(ctx: Context, target: RuleTarget, surface: String): Long? =
        engine(ctx).snooze(target, surface, System.currentTimeMillis())

    @Synchronized
    fun list(ctx: Context): List<ApprovalRule> {
        val eng = engine(ctx)
        eng.pruneExpired(System.currentTimeMillis())
        persistLocked(eng)
        return eng.all().sortedByDescending { it.createdAtMs }
    }

    @Synchronized
    fun revoke(ctx: Context, id: String): Boolean {
        val eng = engine(ctx)
        val removed = eng.revoke(id) != null
        if (removed) persistLocked(eng)
        return removed
    }

    @Synchronized
    fun revokeAll(ctx: Context): Int {
        val eng = engine(ctx)
        val count = eng.revokeAll()
        persistLocked(eng)
        return count
    }

    /** Agent stopped/restarted: session rules + snoozes die. */
    @Synchronized
    fun endSession(ctx: Context, reason: String) {
        val eng = engine(ctx)
        eng.clearSessionRules(reason)
        eng.clearSnoozes()
        persistLocked(eng)
    }

    data class Summary(
        val count: Int,
        val sessionCount: Int,
        val alwaysCount: Int,
        val denyCount: Int,
        val snoozedCount: Int,
        val lastUsedAtMs: Long,
    )

    @Synchronized
    fun summary(ctx: Context): Summary {
        val eng = engine(ctx)
        val now = System.currentTimeMillis()
        eng.pruneExpired(now)
        val all = eng.all()
        return Summary(
            count = all.size,
            sessionCount = all.count { it.scope == RuleScope.SESSION },
            alwaysCount = all.count { it.scope == RuleScope.ALWAYS },
            denyCount = all.count { it.decision == RuleDecision.DENY },
            snoozedCount = eng.snoozedCount(now),
            lastUsedAtMs = all.maxOfOrNull { it.lastUsedAtMs } ?: 0L,
        )
    }
}
