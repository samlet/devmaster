# 由 goreleaser brews 生成/更新的 Homebrew formula 模板。
# 正式发布时请用 goreleaser 生成的 Formula/devmaster.rb，不要手工改 URL/checksum。
class Devmaster < Formula
  desc "devmaster CLI：工作项、claim、agent run 与进度回报"
  homepage "https://github.com/xiaofeiwu/devmaster"
  version "0.1.0"
  license "Apache-2.0"

  on_macos do
    if Hardware::CPU.arm?
      url "https://github.com/xiaofeiwu/devmaster/releases/download/v#{version}/devmaster_#{version}_darwin_arm64.tar.gz"
      sha256 "REPLACE_WITH_GORELEASER_CHECKSUM"
    else
      url "https://github.com/xiaofeiwu/devmaster/releases/download/v#{version}/devmaster_#{version}_darwin_amd64.tar.gz"
      sha256 "REPLACE_WITH_GORELEASER_CHECKSUM"
    end
  end

  on_linux do
    if Hardware::CPU.arm?
      url "https://github.com/xiaofeiwu/devmaster/releases/download/v#{version}/devmaster_#{version}_linux_arm64.tar.gz"
      sha256 "REPLACE_WITH_GORELEASER_CHECKSUM"
    else
      url "https://github.com/xiaofeiwu/devmaster/releases/download/v#{version}/devmaster_#{version}_linux_amd64.tar.gz"
      sha256 "REPLACE_WITH_GORELEASER_CHECKSUM"
    end
  end

  def install
    bin.install "devmaster"
  end

  test do
    system "#{bin}/devmaster", "version"
  end
end
