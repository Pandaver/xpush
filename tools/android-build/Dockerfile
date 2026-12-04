FROM rust:1.90-bookworm

RUN apt-get update && apt-get install -y --no-install-recommends file unzip \
    && rm -rf /var/lib/apt/lists/*
RUN rustup target add aarch64-linux-android
RUN curl --fail --show-error --location --retry 4 \
      https://dl.google.com/android/repository/android-ndk-r27d-linux.zip -o /tmp/ndk.zip \
    && echo "22105e410cf29afcf163760cc95522b9fb981121  /tmp/ndk.zip" | sha1sum -c - \
    && unzip -q /tmp/ndk.zip 'android-ndk-r27d/toolchains/llvm/prebuilt/linux-x86_64/*' -d /opt \
    && rm /tmp/ndk.zip

RUN rustup target add x86_64-linux-android

ENV PATH="/opt/android-ndk-r27d/toolchains/llvm/prebuilt/linux-x86_64/bin:${PATH}" \
    CARGO_TARGET_AARCH64_LINUX_ANDROID_LINKER=aarch64-linux-android31-clang \
    CARGO_TARGET_AARCH64_LINUX_ANDROID_RUSTFLAGS="-C link-arg=-Wl,-z,max-page-size=16384" \
    CC_aarch64_linux_android=aarch64-linux-android31-clang \
    AR_aarch64_linux_android=llvm-ar \
    CARGO_TARGET_X86_64_LINUX_ANDROID_LINKER=x86_64-linux-android31-clang \
    CARGO_TARGET_X86_64_LINUX_ANDROID_RUSTFLAGS="-C link-arg=-Wl,-z,max-page-size=16384" \
    CC_x86_64_linux_android=x86_64-linux-android31-clang \
    AR_x86_64_linux_android=llvm-ar \
    CARGO_TARGET_DIR=/target
WORKDIR /src

