    #if targetEnvironment(simulator)
    private func checkListingFixtureUI(_ expected: String, in directory: URL, attempts: Int) {
        guard attempts > 0 else { return }
        let release = directory.appendingPathComponent("mychef-capture-shopping")
        let shopping = FileManager.default.fileExists(atPath: release.path)
        webView?.evaluateJavaScript("""
            (() => {
              const [week, meal] = \(expected);
              const tab = [...document.querySelectorAll('nav button')].find(
                button => button.textContent.trim() === 'Shopping list');
              if (!tab || document.querySelector('#sign-in-email')) return false;
              if (\(shopping)) {
                if (tab.getAttribute('aria-current') !== 'page') {
                  tab.click();
                  return false;
                }
                return [...document.querySelectorAll('h2')].some(
                  heading => heading.textContent.trim() === 'Shopping list.') &&
                  document.body.innerText.includes('Cherry tomatoes') &&
                  document.body.innerText.includes('Rolled oats');
              }
              return new URLSearchParams(location.search).get('week') === week &&
                [...document.querySelectorAll('.recipe-card h3')].some(title => title.textContent === meal);
            })();
            """) { result, _ in
            if result as? Bool == true {
                let name = shopping ? "mychef-shopping-ready" : "mychef-meals-ready"
                try? Data("ready".utf8).write(to: directory.appendingPathComponent(name), options: .atomic)
                if shopping { return }
            }
            DispatchQueue.main.asyncAfter(deadline: .now() + 1) {
                self.checkListingFixtureUI(expected, in: directory, attempts: attempts - 1)
            }
        }
    }
    #endif
    #if targetEnvironment(simulator)
    private func verifyListingNetworkFence() -> Bool {
        guard ListingCaptureNetwork.active,
              let local = URL(string: "https://localhost:8977/api/native/v1/session"),
              let publicImage = URL(string: "https://res.cloudinary.com/listing-fixture/image/upload/synthetic.png"),
              let publicAPI = URL(string: "https://mychef.dev/api/native/app/v1/profile"),
              let wrongPort = URL(string: "https://localhost:8980/api/native/v1/session"),
              ListingCaptureNetwork.permits(local),
              !ListingCaptureNetwork.permits(publicImage),
              !ListingCaptureNetwork.permits(publicAPI),
              !ListingCaptureNetwork.permits(wrongPort) else { return false }
        do {
            let marker = FileManager.default.temporaryDirectory.appendingPathComponent("mychef-listing-network-verified")
            try Data("loopback-only".utf8).write(to: marker, options: .atomic)
            return true
        } catch { return false }
    }
    #endif
