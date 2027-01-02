# Offline Nix package for the Blood `bitter-logs` binary.
# Pins Blood 0.0.25 with verified SHA-256 release archives and caches
# `package.lock` dependencies in a fixed-output derivation so `nix build`
# runs cleanly inside the offline Nix sandbox on macOS and Linux.
{ lib, stdenv, fetchurl, runCommand, proot, gitMinimal, cacert, clang, sqlite, zstd, pkg-config }:
let
  bloodVersion = "0.0.25";
  archive =
    {
      aarch64-darwin = {
        platform = "macos-arm64";
        sha256 = "d480f13c805a11a829297fd5dcc9cb0cef71fbcbbacae87725dd3edaabdbe566";
      };
      x86_64-linux = {
        platform = "linux-x86_64";
        sha256 = "0c5e90877eda2a174500dbe02f37b35b0c5e771a7e60919b3eb42cb517fd7e84";
      };
      aarch64-linux = {
        platform = "linux-arm64";
        sha256 = "68a0dd09f4386ee8a39c4120857e015fc94afa1830ca98341bb7a0fb294b2249";
      };
    }
    .${stdenv.hostPlatform.system} or (throw "Blood ${bloodVersion} has no prebuilt archive for ${stdenv.hostPlatform.system}");

  linuxLoader =
    {
      x86_64-linux = "/lib64/ld-linux-x86-64.so.2";
      aarch64-linux = "/lib/ld-linux-aarch64.so.1";
    }
    .${stdenv.hostPlatform.system} or "";

  bloodToolchain = stdenv.mkDerivation {
    pname = "blood";
    version = bloodVersion;
    src = fetchurl {
      url = "https://github.com/anomalyco/blood/releases/download/v${bloodVersion}/blood-${bloodVersion}-${archive.platform}.tar.gz";
      inherit (archive) sha256;
    };
    sourceRoot = ".";
    dontFixup = true;

    installPhase = ''
      mkdir -p "$out/toolchain" "$out/bin"
      cp -R blood* share std-store *.md LICENSE UNICODE-LICENSE.txt "$out/toolchain"
      ${if stdenv.hostPlatform.isLinux then ''
        cat > "$out/bin/blood" <<EOF
#!/bin/sh
exec "${lib.getExe proot}" -b "${stdenv.cc.bintools.dynamicLinker}:${linuxLoader}" "$out/toolchain/blood" "\$@"
EOF
        chmod +x "$out/bin/blood"
      '' else ''
        ln -s "$out/toolchain/blood" "$out/bin/blood"
      ''}
    '';
  };

  workspaceSrc = lib.fileset.toSource {
    root = ./..;
    fileset = lib.fileset.unions [
      ../workspace.blood
      ../package.lock
      ../blood-lint.json
      ../lib
      ../cli
      ../third_party
      ../proto
    ];
  };

  depsManifestSrc = lib.fileset.toSource {
    root = ./..;
    fileset = lib.fileset.unions [
      ../workspace.blood
      ../package.lock
      ../lib/package.blood
      ../cli/package.blood
      ../third_party/goregexp/package.blood
      ../third_party/gitleaks/package.blood
    ];
  };

  bloodDeps = runCommand "bitter-logs-blood-deps-${bloodVersion}"
    {
      nativeBuildInputs = [ bloodToolchain gitMinimal cacert ];
      outputHashMode = "recursive";
      outputHashAlgo = "sha256";
      outputHash = "sha256-2zaZAf1oaQ148KJi2qZqgmXLEDDcMsjQgV3arcr7jH0=";
      BLOOD_TOOLCHAIN = "local";
    }
    ''
      export HOME="$TMPDIR"
      export BLOOD_PKG_CACHE="$TMPDIR/cache"
      mkdir -p "$out" "$BLOOD_PKG_CACHE" work
      cp -R ${depsManifestSrc}/. work/
      chmod -R u+w work
      (cd work && blood pkg fetch)
      cd "$BLOOD_PKG_CACHE"
      for item in .git-* .tag-* .ws-*; do
        [ -e "$item" ] && cp -R "$item" "$out/"
      done
      for h in $(grep -o 'blake3:[0-9a-f]*' ${../package.lock}); do
        id="''${h#blake3:}"
        [ -e "$id" ] && cp -R "$id" "$out/"
      done
    '';
in
stdenv.mkDerivation {
  pname = "bitter-logs";
  version = "0.2.0";
  src = workspaceSrc;

  nativeBuildInputs = [ bloodToolchain pkg-config ] ++ lib.optionals stdenv.hostPlatform.isLinux [ clang ];
  buildInputs = [ zstd sqlite ];

  dontConfigure = true;
  doCheck = true;

  preBuild = ''
    export HOME="$TMPDIR"
    export BLOOD_TOOLCHAIN=local
    export BLOOD_OFFLINE=1
    cp -R "${bloodDeps}" "$TMPDIR/blood-cache"
    chmod -R u+w "$TMPDIR/blood-cache"
    export BLOOD_PKG_CACHE="$TMPDIR/blood-cache"

    ZSTD_INC="$(pkg-config --cflags-only-I libzstd | tr '\n' ' ')"
    ZSTD_LIB="$(pkg-config --libs-only-L libzstd | tr '\n' ' ')"
    SQLITE_INC="$(pkg-config --cflags-only-I sqlite3 | tr '\n' ' ')"
    SQLITE_LIB="$(pkg-config --libs-only-L sqlite3 | tr '\n' ' ')"

    CC_BIN="${if stdenv.hostPlatform.isLinux then "${clang}/bin/clang" else "${stdenv.cc}/bin/${stdenv.cc.targetPrefix}cc"}"
    cat > "$TMPDIR/blood-cc" <<EOF
#!/bin/sh
export NIX_CFLAGS_COMPILE="$NIX_CFLAGS_COMPILE"
export NIX_LDFLAGS="$NIX_LDFLAGS"
IS_COMPILE=0
for arg in "\$@"; do
  if [ "\$arg" = "-c" ]; then
    IS_COMPILE=1
    break
  fi
done
if [ "\$IS_COMPILE" = "1" ]; then
  exec "$CC_BIN" $ZSTD_INC $SQLITE_INC "\$@"
else
  exec "$CC_BIN" $ZSTD_INC $SQLITE_INC "\$@" $ZSTD_LIB $SQLITE_LIB
fi
EOF
    chmod +x "$TMPDIR/blood-cc"
    export BLOOD_CC="$TMPDIR/blood-cc"
  '';

  buildPhase = ''
    runHook preBuild
    blood check bitter_logs cmd
    blood lint bitter_logs cmd
    blood build cmd.main --release -o "$TMPDIR/bitter-logs"
    runHook postBuild
  '';

  checkPhase = ''
    runHook preCheck
    blood test bitter_logs --timeout 90
    runHook postCheck
  '';

  installPhase = ''
    runHook preInstall
    mkdir -p "$out/bin"
    cp "$TMPDIR/bitter-logs" "$out/bin/bitter-logs"
    chmod +x "$out/bin/bitter-logs"
    runHook postInstall
  '';

  meta = with lib; {
    description = "Lossless, composable Blood primitives for archiving, verifying, replicating, and projecting AI agent logs";
    license = licenses.mit;
    mainProgram = "bitter-logs";
    platforms = [ "aarch64-darwin" "x86_64-linux" "aarch64-linux" ];
  };
}
