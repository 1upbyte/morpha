import app.morphe.patcher.patch.Patch;
import app.morphe.patcher.patch.PatchKt;
import app.morphe.patcher.patch.Option;
import app.morphe.patcher.patch.OptionKt;
import kotlin.Unit;
import java.io.IOException;
import java.net.InetSocketAddress;
import java.net.Socket;
import java.nio.file.Files;
import java.nio.file.Path;

/** Benign fixture: tests execution/isolation without modifying third-party apps. */
public final class FixturePatch {
    public static final Patch fixture = PatchKt.patch(
        "Fixture patch", "Verify the build sandbox", false, definition -> {
            Option<Boolean> enabled = OptionKt.booleanOption(definition, "enabled", false, null,
                "Enabled", null, true, (option, value) -> true);
            Option<String> label = OptionKt.stringOption(definition, "label", "default", null,
                "Label", null, true, (option, value) -> true);
            definition.execute(() -> {
                if (!Boolean.TRUE.equals(enabled.getValue())) throw new IllegalStateException("boolean option was lost");
                if (!"quoted \"text\" \\ path\nnext".equals(label.getValue())) throw new IllegalStateException("string option was changed");
                for (String name : new String[]{"MORPHA_STORE_PASS", "MORPHA_KEY_PASS", "MORPHA_TOKENS"}) {
                    if (System.getenv(name) != null) throw new IllegalStateException("secret environment exposed");
                }
                for (String name : new String[]{"/secrets/signing.p12", "/data/morpha.db", "/opt/morpha/apksigner.jar"}) {
                    if (Files.exists(Path.of(name))) throw new IllegalStateException("server file exposed");
                }
                try (Socket socket = new Socket()) {
                    socket.connect(new InetSocketAddress("1.1.1.1", 80), 300);
                    throw new IllegalStateException("worker network is available");
                } catch (IOException expected) {
                    // The downloader has networking; the patch process does not.
                }
                System.out.println("fixture isolation checks passed");
                return Unit.INSTANCE;
            });
            return Unit.INSTANCE;
        });
}
