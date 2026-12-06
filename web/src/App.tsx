import { lazy } from 'react';
import { BrowserRouter, Routes, Route } from 'react-router-dom';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import ErrorBoundary from './components/ErrorBoundary';
import Layout from './components/Layout';
import { ToastProvider } from './components/Toast';
import { SystemProvider } from './context/SystemContext';
import Library from './pages/Library';

// Route-level code splitting: only the landing page ships in the initial
// bundle; every other page loads on first navigation (then stays cached).
const Search = lazy(() => import('./pages/Search'));
const BrowseArtist = lazy(() => import('./pages/BrowseArtist'));
const BrowseAlbum = lazy(() => import('./pages/BrowseAlbum'));
const ArtistDetail = lazy(() => import('./pages/ArtistDetail'));
const AlbumDetail = lazy(() => import('./pages/AlbumDetail'));
const Downloads = lazy(() => import('./pages/Downloads'));
const Settings = lazy(() => import('./pages/Settings'));
const BlockedSources = lazy(() => import('./pages/BlockedSources'));

const queryClient = new QueryClient({
  defaultOptions: {
    queries: {
      staleTime: 30_000,
      retry: 1,
    },
  },
});

export default function App() {
  return (
    <ErrorBoundary>
      <QueryClientProvider client={queryClient}>
        <ToastProvider>
          <SystemProvider>
            <BrowserRouter>
              <Routes>
                <Route element={<Layout />}>
                  <Route path="/" element={<Library />} />
                  <Route path="/search" element={<Search />} />
                  <Route path="/browse/artist/:id" element={<BrowseArtist />} />
                  <Route path="/browse/album/:id" element={<BrowseAlbum />} />
                  <Route path="/artist/:id" element={<ArtistDetail />} />
                  <Route path="/album/:id" element={<AlbumDetail />} />
                  <Route path="/downloads" element={<Downloads />} />
                  <Route path="/settings" element={<Settings />} />
                  <Route path="/settings/blocked" element={<BlockedSources />} />
                </Route>
              </Routes>
            </BrowserRouter>
          </SystemProvider>
        </ToastProvider>
      </QueryClientProvider>
    </ErrorBoundary>
  );
}
