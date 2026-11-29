// A pairing link for a gateway this device is signed in to (0.2.2 security update). The payload is
// unsigned and the pins are public, so a link from anyone may carry the real home address and pin with their own
// outside address. A link may therefore change a signed-in pairing only to what the gateway itself answers on
// GET /v1/identity over the pinned home route; any other difference is a new pairing, and the old connection is
// signed out (its device token revoked and deleted) before it pairs. Mirrors LoftCore's PairingLinks.swift and the
// Linux client's pairing.PlanLink.
package no.incremental.loft.core

/** What a pairing link does on this device. The app shows [pairing] and asks before [PairingLinks.apply]. */
sealed class LinkPlan {
    abstract val pairing: Pairing

    /** No sign-in to keep: pair with the link. */
    data class Pair(override val pairing: Pairing) : LinkPlan()

    /** The link changes nothing, or only what the gateway confirmed over the pinned home route: the sign-in stays. */
    data class Keep(override val pairing: Pairing) : LinkPlan()

    /** Anything else: sign out of [old] first (device token revoked and deleted), then pair with the link. */
    data class Replace(override val pairing: Pairing, val old: Pairing) : LinkPlan()
}

object PairingLinks {
    /** The same ways in: home address, the set of pins, outside address and its mode (the name is only shown). */
    fun sameRoutes(a: Pairing, b: Pairing): Boolean =
        a.lanUrl == b.lanUrl && a.pins.toSet() == b.pins.toSet() && a.publicUrl == b.publicUrl && a.publicMode == b.publicMode

    /**
     * [stored]: the pairing now; [signedIn]: a device token is stored; [confirmed]: the gateway's own answer
     * ([GatewayClient.homePairing]) over the pinned home route, null when there is none.
     */
    fun plan(stored: Pairing?, signedIn: Boolean, link: Pairing, confirmed: Pairing?): LinkPlan = when {
        stored == null || !signedIn -> LinkPlan.Pair(link)
        sameRoutes(stored, link) -> LinkPlan.Keep(stored)
        confirmed != null && sameRoutes(confirmed, link) -> LinkPlan.Keep(confirmed)
        else -> LinkPlan.Replace(link, stored)
    }

    /** Ask the signed-in gateway, then plan. */
    suspend fun plan(stored: Pairing?, signedIn: Boolean, link: Pairing, current: GatewayClient?): LinkPlan {
        if (stored == null || !signedIn || sameRoutes(stored, link)) return plan(stored, signedIn, link, null as Pairing?)
        return plan(stored, true, link, current?.homePairing())
    }

    /**
     * Carry the plan out after the person said yes. [signOut] revokes the device token at the old gateway (best
     * effort, over the old pairing's routes) and deletes it here; it runs before the new pairing is stored, so no
     * request with the old token can go to the link's addresses.
     */
    suspend fun apply(plan: LinkPlan, signOut: suspend () -> Unit, store: (Pairing) -> Unit, pairNew: (Pairing) -> Unit) {
        when (plan) {
            is LinkPlan.Keep -> store(plan.pairing)
            is LinkPlan.Replace -> {
                signOut()
                pairNew(plan.pairing)
            }
            is LinkPlan.Pair -> pairNew(plan.pairing)
        }
    }

    /** The live pin as the confirm screen shows it: the form `loft-gateway pair` prints as the key fingerprint. */
    fun fingerprint(p: Pairing): String = p.pins.first()
}
