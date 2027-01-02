# syntax=docker/dockerfile:1
FROM docker.io/library/golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
RUN CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o /out/morpha-server .

FROM docker.io/library/ubuntu:22.04 AS tools
ARG DEBIAN_FRONTEND=noninteractive
RUN apt-get update && apt-get install -y --no-install-recommends \
    ca-certificates curl git make g++ flex bison pkg-config \
    libprotobuf-dev protobuf-compiler libnl-route-3-dev apksigner libbcprov-java \
    && rm -rf /var/lib/apt/lists/*
ARG NSJAIL_REV=f78475530b46d0186111a9096b30725f816b55fe
RUN git clone --depth 1 --branch 3.6 --recurse-submodules https://github.com/google/nsjail /src/nsjail \
    && test "$(git -C /src/nsjail rev-parse HEAD)" = "$NSJAIL_REV" \
    && make -C /src/nsjail -j2 \
    && mkdir /out && cp /src/nsjail/nsjail /out/nsjail \
    && cp -L /usr/share/java/apksigner.jar /out/apksigner.jar \
    && cp -L /usr/share/java/apksig.jar /out/apksig.jar \
    && cp -L /usr/share/java/bcprov.jar /out/bcprov.jar \
    && mkdir /out/licenses \
    && cp /src/nsjail/LICENSE /out/licenses/nsjail-LICENSE \
    && cp /src/nsjail/kafel/LICENSE /out/licenses/kafel-LICENSE \
    && cp /usr/share/doc/apksigner/copyright /out/licenses/apksigner-copyright \
    && cp /usr/share/doc/libapksig-java/copyright /out/licenses/apksig-copyright \
    && cp /usr/share/doc/libbcprov-java/copyright /out/licenses/bcprov-copyright
ARG MORPHE_VERSION=2.10.0
ARG MORPHE_SHA256=7199287f5d45db7fdf05d8f0ff9111b5f8fb259e9e03e210c6a8a090f974bbb1
RUN curl -fL "https://github.com/MorpheApp/morphe-desktop/releases/download/v${MORPHE_VERSION}/morphe-desktop-${MORPHE_VERSION}-all.jar" -o /out/patcher.jar \
    && echo "${MORPHE_SHA256}  /out/patcher.jar" | sha256sum -c -

FROM docker.io/library/eclipse-temurin:21-jdk-jammy AS apksigner-tool
ARG BUILD_TOOLS_VERSION=37
ARG BUILD_TOOLS_SHA256=01af179347cbcd9c208b7f8171f7b21f6dd1d2f85bcd15e88caa51d5d7b86060
RUN curl -fL "https://dl.google.com/android/repository/build-tools_r${BUILD_TOOLS_VERSION}_linux.zip" -o /tmp/build-tools.zip \
    && echo "${BUILD_TOOLS_SHA256}  /tmp/build-tools.zip" | sha256sum -c - \
    && mkdir /out && cd /tmp \
    && jar xf /tmp/build-tools.zip android-37.0/lib/apksigner.jar android-37.0/NOTICE.txt \
    && cp /tmp/android-37.0/lib/apksigner.jar /out/apksigner.jar \
    && cp /tmp/android-37.0/NOTICE.txt /out/apksigner-NOTICE.txt \
    && rm -rf /tmp/build-tools.zip /tmp/android-37.0

FROM docker.io/library/eclipse-temurin:21-jre-jammy AS worker-root
RUN mkdir -p /work /proc /dev /opt/morpha \
    && touch /dev/null /dev/random /dev/urandom
COPY --from=tools /out/patcher.jar /opt/morpha/patcher.jar

FROM docker.io/library/eclipse-temurin:21-jre-jammy AS runtime
RUN apt-get update && apt-get install -y --no-install-recommends libprotobuf23 libnl-route-3-200 \
    && rm -rf /var/lib/apt/lists/* \
    && groupadd -g 10001 morpha && useradd -u 10001 -g 10001 -M -s /usr/sbin/nologin morpha \
    && mkdir /data && chown 10001:10001 /data
COPY --from=worker-root / /opt/morpha/rootfs/
RUN mkdir -p /opt/morpha/rootfs/dev /opt/morpha/rootfs/proc /opt/morpha/rootfs/work \
    && touch /opt/morpha/rootfs/dev/null /opt/morpha/rootfs/dev/random /opt/morpha/rootfs/dev/urandom
COPY --from=tools /out/nsjail /usr/local/bin/nsjail
COPY --from=apksigner-tool /out/apksigner.jar /opt/morpha/apksigner.jar
COPY --from=tools /out/bcprov.jar /opt/morpha/bcprov.jar
COPY --from=tools /out/licenses/ /usr/share/doc/morpha-upstream/
COPY --from=apksigner-tool /out/apksigner-NOTICE.txt /usr/share/doc/morpha-upstream/apksigner-NOTICE.txt
COPY --from=build /out/morpha-server /usr/local/bin/morpha-server
COPY deploy/worker.policy deploy/worker.cfg /opt/morpha/
USER 10001:10001
WORKDIR /data
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/morpha-server"]

# Optional integration target. None of these fixture tools/keys enter production.
FROM docker.io/library/eclipse-temurin:21-jdk-jammy AS fixtures
RUN apt-get update && apt-get install -y --no-install-recommends aapt android-framework-res openssl \
    && rm -rf /var/lib/apt/lists/*
WORKDIR /fixtures
COPY --from=tools /out/patcher.jar /out/bcprov.jar ./
COPY --from=apksigner-tool /out/apksigner.jar ./
COPY test/FixturePatch.java test/AndroidManifest.xml ./
RUN javac --release 17 -cp patcher.jar FixturePatch.java \
    && jar --create --file fixture.mpp FixturePatch.class \
    && aapt package -f -M AndroidManifest.xml -I /usr/share/android-framework-res/framework-res.apk -F fixture.apk \
    && keytool -genkeypair -alias Morphe -dname CN=MorphaFixture -keyalg RSA -keysize 2048 \
       -validity 1 -storetype PKCS12 -keystore signing.p12 -storepass fixture-password -keypass fixture-password \
    && java -cp apksigner.jar com.android.apksigner.ApkSignerTool sign \
       --ks signing.p12 --ks-type PKCS12 --ks-key-alias Morphe --ks-pass pass:fixture-password --key-pass pass:fixture-password \
       --v4-signing-enabled false --out fixture-signed.apk fixture.apk \
    && keytool -genkeypair -alias Morphe -dname CN=MorphaBKSFixture -keyalg RSA -keysize 2048 \
       -validity 1 -storetype BKS -keystore signing.bks -storepass fixture-password -keypass fixture-password \
       -providerclass org.bouncycastle.jce.provider.BouncyCastleProvider -providerpath bcprov.jar \
    && openssl req -x509 -newkey rsa:2048 -nodes -keyout negative.key -out negative.crt \
       -set_serial -1 -days 1 -subj /CN=MorphaNegativeSerialFixture \
    && openssl pkcs12 -export -inkey negative.key -in negative.crt -name Morphe \
       -out signing-negative.p12 -passout pass:fixture-password \
    && rm negative.key negative.crt

FROM runtime AS integration
COPY --from=fixtures /fixtures/fixture.apk /fixtures/fixture-signed.apk /fixtures/fixture.mpp /fixtures/
COPY --from=fixtures --chown=10001:10001 /fixtures/signing.p12 /fixtures/signing.bks /fixtures/signing-negative.p12 /secrets/
COPY --from=testbin /integration.test /usr/local/bin/integration.test
ENTRYPOINT ["/usr/local/bin/integration.test"]

FROM runtime AS production
