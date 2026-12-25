{ pkgs ? import <nixpkgs> { config = { allowUnfree = true; android_sdk.accept_license = true; }; } }:
let
  android = pkgs.androidenv.composeAndroidPackages {
    platformVersions = [ "37.1" "35" ];
    buildToolsVersions = [ "36.0.0" "37.0.0" ];
    includeEmulator = true;
    includeSystemImages = true;
    systemImageTypes = [ "google_apis" ];
    abiVersions = [ "x86_64" ];
    includeCmake = false;
  };
in pkgs.mkShell {
  packages = [ pkgs.jdk25 pkgs.python3 pkgs.gnutar pkgs.ripgrep android.androidsdk ];
  JAVA_HOME = "${pkgs.jdk25}";
  ANDROID_HOME = "${android.androidsdk}/libexec/android-sdk";
  ANDROID_SDK_ROOT = "${android.androidsdk}/libexec/android-sdk";
  GRADLE_OPTS = "-Dorg.gradle.project.android.aapt2FromMavenOverride=${android.androidsdk}/libexec/android-sdk/build-tools/37.0.0/aapt2";
}
