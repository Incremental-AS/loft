package no.incremental.loft.core

import kotlinx.coroutines.runBlocking
import okhttp3.OkHttpClient
import okhttp3.mockwebserver.Dispatcher
import okhttp3.mockwebserver.MockResponse
import okhttp3.mockwebserver.MockWebServer
import okhttp3.mockwebserver.RecordedRequest
import okhttp3.tls.HandshakeCertificates
import okhttp3.tls.HeldCertificate
import org.junit.After
import org.junit.Assert.assertEquals
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Assert.fail
import org.junit.Before
import org.junit.Test
import java.net.InetAddress
import java.util.Collections

/**
 * The 0.2.2 security update: a pairing link that keeps the home address and pin and brings its own outside address
 * never gets the device token. Real TLS: the home listener is pinned (self-signed), the outside addresses use web PKI.
 */
class PairingLinksTest {
    private val loopback = InetAddress.getByName("127.0.0.1")
    private val homeCert = HeldCertificate.Builder().commonName("loft direct").addSubjectAlternativeName("gateway.invalid").build()
    private val otherCert = HeldCertificate.Builder().commonName("look-alike").addSubjectAlternativeName("gateway.invalid").build()
    private val webCert = HeldCertificate.Builder().commonName("outside").addSubjectAlternativeName("127.0.0.1").build()
    private val pin = Spki.pin(homeCert.certificate)
    private val standby = Spki.pin(otherCert.certificate)

    private lateinit var home: MockWebServer
    private lateinit var real: MockWebServer
    private lateinit var evil: MockWebServer
    private val seen = Collections.synchronizedList(mutableListOf<Pair<String, RecordedRequest>>())
    private var identityPairing: String? = null
    private val token = StoredToken("nst_dev.secret-a", "dev", System.currentTimeMillis(), Long.MAX_VALUE)

    private fun server(name: String, cert: HeldCertificate) = MockWebServer().apply {
        useHttps(HandshakeCertificates.Builder().heldCertificate(cert).build().sslSocketFactory(), false)
        dispatcher = object : Dispatcher() {
            override fun dispatch(request: RecordedRequest): MockResponse {
                seen += name to request
                val ok = MockResponse().setHeader("Content-Type", "application/json")
                return when {
                    request.path == "/healthz" -> ok.setBody("""{"service":"loft","route":"${if (name == "home") "direct" else "public"}"}""")
                    request.path == "/v1/identity" && name == "home" ->
                        ok.setBody("""{"direct_spki_sha256":["$pin"]${identityPairing?.let { ",\"pairing\":$it" } ?: ""}}""")
                    request.method == "DELETE" && request.path == "/v1/auth/device/dev" -> ok.setBody("""{"ok":true}""")
                    request.path == "/v1/me" -> ok.setBody("""{"nas_user":"u","device_id":"dev","device_name":"P","route":"x"}""")
                    else -> ok.setResponseCode(404).setBody("""{"error":"not_found"}""")
                }
            }
        }
        start(loopback, 0)
    }

    @Before fun setUp() {
        home = server("home", homeCert)
        real = server("real", webCert)
        evil = server("evil", webCert)
    }

    @After fun tearDown() {
        listOf(home, real, evil).forEach { runCatching { it.shutdown() } }
    }

    private fun origin(s: MockWebServer) = "https://127.0.0.1:${s.port}"
    private val stored get() = Pairing("Home", origin(home), listOf(pin), origin(real), PublicMode.TUNNEL)

    private val pki: OkHttpClient = HttpClients.base().newBuilder().apply {
        val hc = HandshakeCertificates.Builder().addTrustedCertificate(webCert.certificate).build()
        sslSocketFactory(hc.sslSocketFactory(), hc.trustManager)
    }.build()

    private fun client(p: Pairing, tokens: TokenStore): GatewayClient {
        val pinned = HttpClients.pinned(HttpClients.base(), PinSource { p.pins.toSet() })
        return GatewayClient(RouteSelector(p), tokens, pinned, pki).apply { autoProbe = false; retryDelaysMs = listOf(1) }
    }

    private fun bearerTo(name: String) = seen.filter { (n, r) -> n == name && r.getHeader("Authorization") != null }

    /** The attack: the real home address and pin, the attacker's own tunnel. */
    @Test fun aLinkWithAnotherTunnelSignsOutFirstAndTheTokenNeverReachesIt() = runBlocking {
        identityPairing = stored.toJson()
        val tokens = MemoryTokenStore(token)
        var pairing = stored
        val link = stored.copy(publicUrl = origin(evil))
        val plan = PairingLinks.plan(pairing, true, link, client(pairing, tokens))
        assertTrue(plan is LinkPlan.Replace)
        assertEquals(origin(evil), plan.pairing.publicUrl)
        // the gateway was asked over its pinned home address, without the token
        val asked = seen.single { it.second.path == "/v1/identity" }
        assertEquals("home", asked.first)
        assertNull(asked.second.getHeader("Authorization"))

        val old = client(pairing, tokens)
        PairingLinks.apply(plan,
            signOut = { old.revoke(tokens.load()!!.deviceId); tokens.clear() },
            store = { fail("a new pairing never updates the old one in place") },
            pairNew = { pairing = it })
        assertEquals(link, pairing)
        assertNull("the device token is deleted", tokens.load())
        // the revoke went to the user's own gateway (over the stored routes: its own tunnel here), with the token
        val revokes = seen.filter { it.second.method == "DELETE" }
        assertEquals(listOf("Bearer nst_dev.secret-a"), revokes.map { it.second.getHeader("Authorization") })
        assertEquals(listOf("real"), revokes.map { it.first })

        // The next off-home sync goes out over the link's tunnel: nothing to send.
        home.shutdown()
        val after = client(pairing, tokens)
        after.selector.homeFailed()
        try {
            after.me()
            fail("signed out")
        } catch (e: GatewayException.NotSignedIn) {
        }
        assertEquals(emptyList<Any>(), bearerTo("evil"))
        assertEquals(0, evil.requestCount)
    }

    @Test fun theGatewayConfirmsANewPinAndTheSignInStays() = runBlocking {
        val rotated = stored.copy(pins = listOf(pin, standby))
        identityPairing = rotated.copy(name = "Home NAS").toJson()
        val tokens = MemoryTokenStore(token)
        val plan = PairingLinks.plan(stored, true, rotated, client(stored, tokens))
        assertTrue(plan is LinkPlan.Keep)
        assertEquals(listOf(pin, standby), plan.pairing.pins)
        assertEquals("the name is the gateway's, not the link's", "Home NAS", plan.pairing.name)
        var kept: Pairing? = null
        PairingLinks.apply(plan, signOut = { fail("no sign-out") }, store = { kept = it }, pairNew = { fail("not new") })
        assertEquals(plan.pairing, kept)
        assertNotNull(tokens.load())
    }

    @Test fun theGatewayMovedItsTunnelAndSaysSo() = runBlocking {
        val moved = stored.copy(publicUrl = origin(evil))
        identityPairing = moved.toJson()
        assertEquals(LinkPlan.Keep(moved), PairingLinks.plan(stored, true, moved, client(stored, MemoryTokenStore(token))))
    }

    @Test fun offHomeAnyChangeIsANewPairing() = runBlocking {
        home.shutdown()
        val link = stored.copy(pins = listOf(pin, standby))
        assertTrue(PairingLinks.plan(stored, true, link, client(stored, MemoryTokenStore(token))) is LinkPlan.Replace)
    }

    @Test fun anOlderGatewayThatDoesNotSayMeansANewPairing() = runBlocking {
        identityPairing = null
        val link = stored.copy(pins = listOf(pin, standby))
        assertTrue(PairingLinks.plan(stored, true, link, client(stored, MemoryTokenStore(token))) is LinkPlan.Replace)
    }

    @Test fun aLookAlikeAtTheHomeAddressIsNotAsked() = runBlocking {
        // the home address answers with another key: the pinned handshake fails before any request
        identityPairing = stored.copy(publicUrl = origin(evil)).toJson()
        val wrongPins = stored.copy(pins = listOf(standby))
        val c = client(wrongPins, MemoryTokenStore(token))
        assertNull(c.homePairing())
        assertEquals(0, home.requestCount)
    }

    @Test fun theSameLinkAgainChangesNothingAndAsksNobody() = runBlocking {
        val again = stored.copy(name = "Renamed by the link", pins = stored.pins.reversed())
        assertEquals(LinkPlan.Keep(stored), PairingLinks.plan(stored, true, again, client(stored, MemoryTokenStore(token))))
        assertEquals(0, home.requestCount)
    }

    @Test fun notSignedInIsAPlainPairing() = runBlocking {
        val link = stored.copy(publicUrl = origin(evil))
        assertEquals(LinkPlan.Pair(link), PairingLinks.plan(stored, false, link, client(stored, MemoryTokenStore())))
        assertEquals(LinkPlan.Pair(link), PairingLinks.plan(null, false, link, null as GatewayClient?))
        assertEquals(0, home.requestCount)
    }

    @Test fun theFingerprintIsTheLivePin() {
        assertEquals(pin, PairingLinks.fingerprint(stored.copy(pins = listOf(pin, standby))))
    }
}
