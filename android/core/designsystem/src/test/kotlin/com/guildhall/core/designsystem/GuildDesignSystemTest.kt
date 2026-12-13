package com.guildhall.core.designsystem

import org.junit.Assert.assertEquals
import org.junit.Assert.assertNotEquals
import org.junit.Assert.assertTrue
import org.junit.Test

class GuildDesignSystemTest {
    @Test
    fun allGeneratedIconsResolveToUniqueDrawableResources() {
        val ids = GuildIcon.entries.map { it.drawableResId }
        assertTrue(ids.isNotEmpty())
        assertTrue(ids.all { it != 0 })
        assertEquals(ids.size, ids.toSet().size)
    }

    @Test
    fun lightAndDarkColorSchemesUseDistinctSurfaceCanvasTokens() {
        assertNotEquals(GuildLightColors.surfaceCanvas, GuildDarkColors.surfaceCanvas)
        assertNotEquals(GuildLightColors.textPrimary, GuildDarkColors.textPrimary)
        assertEquals(GuildLightColors.brandPrimary, guildLightMaterialColorScheme().primary)
        assertEquals(GuildDarkColors.brandPrimary, guildDarkMaterialColorScheme().primary)
    }
}
