import { Link } from 'react-router';
import { Empty } from '../components/ui';

export function NotFoundPage() {
  return (
    <Empty title="No such page">
      <Link to="/">Back to activity</Link>
    </Empty>
  );
}
