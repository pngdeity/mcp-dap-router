class McpDapRouter < Formula
  desc "Multi-session Debug Adapter Protocol router with MCP and dapctl CLI frontends"
  homepage "https://github.com/pngdeity/mcp-dap-router"
  version "0.1.0"
  license "Apache-2.0"

  on_macos do
    if Hardware::CPU.arm?
      url "https://github.com/pngdeity/mcp-dap-router/releases/download/v#{version}/mcp-dap-router_#{version}_darwin_arm64.tar.gz"
      sha256 "PLACEHOLDER_DARWIN_ARM64_SHA256"
    else
      url "https://github.com/pngdeity/mcp-dap-router/releases/download/v#{version}/mcp-dap-router_#{version}_darwin_amd64.tar.gz"
      sha256 "PLACEHOLDER_DARWIN_AMD64_SHA256"
    end
  end

  on_linux do
    if Hardware::CPU.arm?
      url "https://github.com/pngdeity/mcp-dap-router/releases/download/v#{version}/mcp-dap-router_#{version}_linux_arm64.tar.gz"
      sha256 "PLACEHOLDER_LINUX_ARM64_SHA256"
    else
      url "https://github.com/pngdeity/mcp-dap-router/releases/download/v#{version}/mcp-dap-router_#{version}_linux_amd64.tar.gz"
      sha256 "PLACEHOLDER_LINUX_AMD64_SHA256"
    end
  end

  def install
    bin.install "mcp-dap-router", "dapctl"
    pkgshare.install "skills/dapctl/SKILL.md"
  end

  def caveats
    <<~EOS
      Run `dapctl adapters` to check which local debug adapters are installed and ready.
      Agent skill documentation is installed at:
        #{pkgshare}/SKILL.md
    EOS
  end

  test do
    assert_match version.to_s, shell_output("#{bin}/dapctl version")
    assert_match version.to_s, shell_output("#{bin}/mcp-dap-router --version")
  end
end
