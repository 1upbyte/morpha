package app.morpha.fixture

import app.morphe.patcher.patch.patch
import app.morphe.patcher.patch.Compatibility
import app.morphe.patcher.patch.AppTarget

// Loaded from real dex by the manager's production patch metadata loader.
val integrationPatch = patch(name = "Integration patch") {
    compatibleWith(Compatibility(packageName = "app.morpha.fixture", name = "Fixture", targets = listOf(AppTarget("2.0"), AppTarget("1.0"))))
    execute { }
}
