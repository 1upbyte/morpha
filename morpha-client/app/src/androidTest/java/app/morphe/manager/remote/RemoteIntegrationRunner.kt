package app.morphe.manager.remote

import android.app.Application
import android.content.Context
import androidx.test.runner.AndroidJUnitRunner
import app.morphe.manager.di.*
import app.morphe.manager.notification.NotificationChannels
import org.koin.android.ext.koin.androidContext
import org.koin.androidx.workmanager.koin.workManagerFactory
import org.koin.core.context.startKoin

class RemoteIntegrationRunner : AndroidJUnitRunner() {
    override fun newApplication(cl: ClassLoader, className: String, context: Context): Application =
        super.newApplication(cl, RemoteIntegrationApplication::class.java.name, context)
}

/** Uses the production graph and workers, without unrelated startup network requests. */
class RemoteIntegrationApplication : Application() {
    override fun onCreate() {
        super.onCreate()
        startKoin {
            androidContext(this@RemoteIntegrationApplication)
            workManagerFactory()
            modules(httpModule, preferencesModule, repositoryModule, serviceModule, managerModule,
                workerModule, viewModelModule, databaseModule)
        }
        NotificationChannels.create(this)
    }
}
